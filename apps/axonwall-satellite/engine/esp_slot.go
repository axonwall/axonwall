//go:build linux

package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

const defaultESPMountDir = "/run/axonwall-esp"

var (
	espMu             sync.Mutex
	espCandidatePaths = []string{
		"/dev/disk/by-partlabel/EFI System Partition",
		"/dev/disk/by-partlabel/EFI-SYSTEM",
		"/dev/disk/by-partlabel/ESP",
		"/dev/disk/by-partlabel/efi",
		"/dev/disk/by-label/AXONWALL_ESP",
		"/dev/disk/by-label/ESP",
		"/dev/disk/by-label/EFI",
	}
	espMountFn   = defaultMountVFAT
	espUnmountFn = defaultUnmountESP
)

// PendingESPSlotRecord tracks an A/B UKI image written to the hardware EFI System
// Partition prior to a kexec jump and awaiting post-boot Hub mTLS confirmation.
type PendingESPSlotRecord struct {
	Slot     string `json:"slot"`
	Sha256   string `json:"sha256"`
	StagedAt int64  `json:"stagedAt"`
}

// CommittedESPSlotResult is returned in COMMAND_ACK when COMMIT_UKI_SLOT promotes
// a staged slot onto /EFI/BOOT/BOOTX64.EFI (or BOOTAA64.EFI on arm64).
type CommittedESPSlotResult struct {
	Committed bool   `json:"committed"`
	Slot      string `json:"slot,omitempty"`
	Sha256    string `json:"sha256,omitempty"`
	BootPath  string `json:"bootPath,omitempty"`
	Note      string `json:"note,omitempty"`
}

func defaultMountVFAT(dev, target string) error {
	return syscall.Mount(dev, target, "vfat", syscall.MS_NOEXEC|syscall.MS_NOSUID|syscall.MS_NODEV, "")
}

func defaultUnmountESP(target string) error {
	syscall.Sync()
	return syscall.Unmount(target, 0)
}

func efiBootBinaryRelPath(goarch string) string {
	if goarch == "arm64" {
		return filepath.Join("EFI", "BOOT", "BOOTAA64.EFI")
	}
	return filepath.Join("EFI", "BOOT", "BOOTX64.EFI")
}

// DetectHardwareESPDevice locates a bare-metal EFI System Partition block device if present.
// On diskless Hosted Edge VMs this returns "", cleanly making ESP operations no-ops unless explicitly required.
func DetectHardwareESPDevice() string {
	if envDev := strings.TrimSpace(os.Getenv("AXONWALL_ESP_DEVICE")); envDev != "" {
		if st, err := os.Stat(envDev); err == nil && !st.IsDir() {
			return envDev
		}
	}
	for _, cand := range espCandidatePaths {
		if resolved, err := filepath.EvalSymlinks(cand); err == nil {
			if st, sErr := os.Stat(resolved); sErr == nil && !st.IsDir() {
				return resolved
			}
		}
	}
	return ""
}

// NormalizeUKISlot validates a slot identifier ("A" or "B"), choosing the inactive
// slot opposite /proc/cmdline's axonwall.slot when targetSlot is empty.
func NormalizeUKISlot(targetSlot, runningCmdline string) (string, error) {
	t := strings.ToUpper(strings.TrimSpace(targetSlot))
	if t == "A" || t == "B" {
		return t, nil
	}
	if t != "" {
		return "", fmt.Errorf("invalid UKI targetSlot %q (must be A or B)", targetSlot)
	}
	active := strings.ToUpper(strings.TrimSpace(ParseKernelCmdline(runningCmdline).UkiSlot))
	if active == "A" {
		return "B", nil
	}
	return "A", nil
}

// StageVerifiedUKIOnESP writes a SHA-256-verified UKI image to /EFI/axonwall/slot-<X>.efi
// on a bare-metal EFI System Partition WITHOUT overwriting /EFI/BOOT/BOOTX64.EFI yet,
// so a hardware watchdog reset during kexec falls back to the known-good UEFI image.
func StageVerifiedUKIOnESP(verifiedImagePath, expectedSha256, targetSlot string) (bool, string, error) {
	return stageVerifiedUKIOnESPWithRoot(verifiedImagePath, expectedSha256, targetSlot, "")
}

func stageVerifiedUKIOnESPWithRoot(verifiedImagePath, expectedSha256, targetSlot, mountedRootOverride string) (bool, string, error) {
	espMu.Lock()
	defer espMu.Unlock()

	cmdlineBytes, _ := os.ReadFile("/proc/cmdline")
	slot, err := NormalizeUKISlot(targetSlot, string(cmdlineBytes))
	if err != nil {
		return false, "", err
	}

	expectedSha := strings.ToLower(strings.TrimSpace(expectedSha256))
	if !sha256HexRe.MatchString(expectedSha) {
		return false, "", errors.New("expectedSha256 must be a 64-character hex digest")
	}

	mountRoot := mountedRootOverride
	if mountRoot == "" {
		espDev := DetectHardwareESPDevice()
		if espDev == "" {
			return false, "", nil
		}
		if err := os.MkdirAll(defaultESPMountDir, 0o700); err != nil {
			return false, "", fmt.Errorf("mkdir ESP mount dir: %w", err)
		}
		if err := espMountFn(espDev, defaultESPMountDir); err != nil {
			return false, "", fmt.Errorf("mount ESP %s: %w", espDev, err)
		}
		defer func() {
			_ = espUnmountFn(defaultESPMountDir)
		}()
		mountRoot = defaultESPMountDir
	}

	slotDir := filepath.Join(mountRoot, "EFI", "axonwall")
	if err := os.MkdirAll(slotDir, 0o755); err != nil {
		return false, "", fmt.Errorf("mkdir %s: %w", slotDir, err)
	}

	dstSlotPath := filepath.Join(slotDir, fmt.Sprintf("slot-%s.efi", slot))
	actualSha, err := copyAndVerifyFileAtomic(verifiedImagePath, dstSlotPath)
	if err != nil {
		return false, "", err
	}
	if actualSha != expectedSha {
		_ = os.Remove(dstSlotPath)
		return false, "", fmt.Errorf("ESP staged slot digest mismatch: expected %s, got %s", expectedSha, actualSha)
	}

	rec := PendingESPSlotRecord{
		Slot:     slot,
		Sha256:   expectedSha,
		StagedAt: time.Now().Unix(),
	}
	recBytes, _ := json.Marshal(rec)
	pendingPath := filepath.Join(slotDir, "pending-slot.json")
	if err := writeBytesAtomicSync(pendingPath, recBytes, 0o600); err != nil {
		return false, "", fmt.Errorf("write pending-slot.json: %w", err)
	}
	_ = os.MkdirAll("/run/axonwall", 0o700)
	_ = os.WriteFile("/run/axonwall/pending-esp-slot", []byte(slot), 0o600)

	slog.Info("Staged verified UKI image onto hardware ESP A/B slot (awaiting post-kexec COMMIT_UKI_SLOT)", "slot", slot, "sha256", expectedSha)
	return true, slot, nil
}

// ReadPendingESPSlotHint returns any cached pending ESP slot hint without mounting block devices.
func ReadPendingESPSlotHint() string {
	if b, err := os.ReadFile("/run/axonwall/pending-esp-slot"); err == nil {
		return strings.TrimSpace(string(b))
	}
	return ""
}

// CommitPendingUKISlotOnESP promotes a verified staged slot (/EFI/axonwall/slot-<X>.efi)
// onto /EFI/BOOT/BOOTX64.EFI (or BOOTAA64.EFI) once the kexec-booted UKI has re-established
// its authenticated mTLS session with the Axonwall Hub.
func CommitPendingUKISlotOnESP() (CommittedESPSlotResult, error) {
	return commitPendingUKISlotWithRoot("", runtime.GOARCH)
}

func commitPendingUKISlotWithRoot(mountedRootOverride, goarch string) (CommittedESPSlotResult, error) {
	espMu.Lock()
	defer espMu.Unlock()

	mountRoot := mountedRootOverride
	if mountRoot == "" {
		espDev := DetectHardwareESPDevice()
		if espDev == "" {
			return CommittedESPSlotResult{
				Committed: false,
				Note:      "no bare-metal EFI System Partition detected (diskless/VM runtime)",
			}, nil
		}
		if err := os.MkdirAll(defaultESPMountDir, 0o700); err != nil {
			return CommittedESPSlotResult{}, fmt.Errorf("mkdir ESP mount dir: %w", err)
		}
		if err := espMountFn(espDev, defaultESPMountDir); err != nil {
			return CommittedESPSlotResult{}, fmt.Errorf("mount ESP %s: %w", espDev, err)
		}
		defer func() {
			_ = espUnmountFn(defaultESPMountDir)
		}()
		mountRoot = defaultESPMountDir
	}

	slotDir := filepath.Join(mountRoot, "EFI", "axonwall")
	pendingPath := filepath.Join(slotDir, "pending-slot.json")
	pendingRaw, err := os.ReadFile(pendingPath)
	if err != nil {
		if os.IsNotExist(err) {
			_ = os.Remove("/run/axonwall/pending-esp-slot")
			return CommittedESPSlotResult{
				Committed: false,
				Note:      "no pending staged UKI slot on ESP",
			}, nil
		}
		return CommittedESPSlotResult{}, fmt.Errorf("read pending-slot.json: %w", err)
	}

	var rec PendingESPSlotRecord
	if err := json.Unmarshal(pendingRaw, &rec); err != nil {
		return CommittedESPSlotResult{}, fmt.Errorf("corrupt pending-slot.json: %w", err)
	}
	slot := strings.ToUpper(strings.TrimSpace(rec.Slot))
	if slot != "A" && slot != "B" {
		return CommittedESPSlotResult{}, fmt.Errorf("invalid slot %q in pending-slot.json", rec.Slot)
	}
	expectedSha := strings.ToLower(strings.TrimSpace(rec.Sha256))
	if !sha256HexRe.MatchString(expectedSha) {
		return CommittedESPSlotResult{}, errors.New("invalid sha256 in pending-slot.json")
	}

	stagedSlotPath := filepath.Join(slotDir, fmt.Sprintf("slot-%s.efi", slot))
	bootRel := efiBootBinaryRelPath(goarch)
	bootDstPath := filepath.Join(mountRoot, bootRel)
	if err := os.MkdirAll(filepath.Dir(bootDstPath), 0o755); err != nil {
		return CommittedESPSlotResult{}, fmt.Errorf("mkdir %s: %w", filepath.Dir(bootDstPath), err)
	}

	// Preserve previous UEFI boot binary as rollback.efi before promoting the new slot.
	if _, statErr := os.Stat(bootDstPath); statErr == nil {
		rollbackPath := filepath.Join(slotDir, "rollback.efi")
		_, _ = copyAndVerifyFileAtomic(bootDstPath, rollbackPath)
	}

	actualSha, err := copyAndVerifyFileAtomic(stagedSlotPath, bootDstPath)
	if err != nil {
		return CommittedESPSlotResult{}, fmt.Errorf("promote slot-%s.efi to %s: %w", slot, bootRel, err)
	}
	if actualSha != expectedSha {
		return CommittedESPSlotResult{}, fmt.Errorf("promoted UKI digest mismatch: expected %s, got %s", expectedSha, actualSha)
	}

	activeBytes, _ := json.Marshal(map[string]any{
		"slot":        slot,
		"sha256":      expectedSha,
		"committedAt": time.Now().Unix(),
	})
	_ = writeBytesAtomicSync(filepath.Join(slotDir, "active-slot.json"), activeBytes, 0o600)
	_ = os.Remove(pendingPath)
	_ = os.Remove("/run/axonwall/pending-esp-slot")

	slog.Info("Committed verified UKI slot onto hardware EFI System Partition", "slot", slot, "bootPath", "/"+bootRel, "sha256", expectedSha)
	return CommittedESPSlotResult{
		Committed: true,
		Slot:      slot,
		Sha256:    expectedSha,
		BootPath:  "/" + filepath.ToSlash(bootRel),
	}, nil
}

func copyAndVerifyFileAtomic(srcPath, dstPath string) (string, error) {
	sf, err := os.Open(srcPath)
	if err != nil {
		return "", err
	}
	defer sf.Close()

	tmpPath := dstPath + ".tmp"
	df, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return "", err
	}

	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(df, h), sf); err != nil {
		_ = df.Close()
		_ = os.Remove(tmpPath)
		return "", err
	}
	if err := df.Sync(); err != nil {
		_ = df.Close()
		_ = os.Remove(tmpPath)
		return "", err
	}
	if err := df.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func writeBytesAtomicSync(dstPath string, data []byte, perm os.FileMode) error {
	tmpPath := dstPath + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, dstPath)
}
