package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

const defaultLKGMountDir = "/run/axonwall-lkg-mnt"

var (
	lkgMu        sync.Mutex
	lkgHashCache = make(map[string]string)
)

// LKGBootState captures persisted Last-Known-Good runtime state reloaded on cold power-on.
type LKGBootState struct {
	NftablesScript string              `json:"nftablesScript,omitempty"`
	Interfaces     []EdgeInterfaceSpec `json:"interfaces,omitempty"`
	Routes         []EdgeRouteSpec     `json:"routes,omitempty"`
	Vrrp           *EdgeVrrpSpec       `json:"vrrp,omitempty"`
	DhcpFallback   *EdgeDhcpServerSpec `json:"dhcpFallback,omitempty"`
	EdgeVault      *EdgeVaultPolicy    `json:"edgeVault,omitempty"`
}

func lkgDirOverride() string {
	return strings.TrimSpace(os.Getenv("AXONWALL_LKG_DIR"))
}

// SaveLKGComponent persists a single named configuration blob onto the cidata partition
// under /axonwall-lkg/<name>, ONLY mounting and writing when its SHA-256 actually changes
// (zero disk I/O during steady-state operation).
func SaveLKGComponent(name string, data []byte) error {
	clean := filepath.Base(strings.TrimSpace(name))
	if clean == "" || clean == "." || clean == ".." {
		return nil
	}
	sum := sha256.Sum256(data)
	hexSum := hex.EncodeToString(sum[:])

	lkgMu.Lock()
	defer lkgMu.Unlock()
	if lkgHashCache[clean] == hexSum {
		return nil // Unchanged: zero mount, zero flash wear.
	}

	if dir := lkgDirOverride(); dir != "" {
		if err := writeAtomicFile(filepath.Join(dir, clean), data, 0o600); err != nil {
			return err
		}
		lkgHashCache[clean] = hexSum
		return nil
	}

	dev := detectCidataDevice()
	if dev == "" {
		return nil
	}
	if err := os.MkdirAll(defaultLKGMountDir, 0o700); err != nil {
		return err
	}
	if err := syscall.Mount(dev, defaultLKGMountDir, "vfat", syscall.MS_NOEXEC|syscall.MS_NOSUID|syscall.MS_NODEV, ""); err != nil {
		slog.Debug("LKG cidata rw mount skipped", "device", dev, "error", err)
		return nil
	}
	defer func() {
		syscall.Sync()
		_ = syscall.Unmount(defaultLKGMountDir, 0)
	}()

	lkgRoot := filepath.Join(defaultLKGMountDir, "axonwall-lkg")
	if err := writeAtomicFile(filepath.Join(lkgRoot, clean), data, 0o600); err != nil {
		return err
	}
	lkgHashCache[clean] = hexSum
	slog.Info("Persisted LKG state snapshot to cidata", "component", clean, "sha256", hexSum[:12])
	return nil
}

// LoadLKGBootState reads persisted /axonwall-lkg/* state read-only during cold PID 1 boot.
func LoadLKGBootState() LKGBootState {
	var st LKGBootState
	if dir := lkgDirOverride(); dir != "" {
		return readLKGFromDir(dir)
	}
	dev := detectCidataDevice()
	if dev == "" {
		return st
	}
	if err := os.MkdirAll(defaultLKGMountDir, 0o700); err != nil {
		return st
	}
	if err := syscall.Mount(dev, defaultLKGMountDir, "vfat", syscall.MS_RDONLY|syscall.MS_NOEXEC|syscall.MS_NOSUID|syscall.MS_NODEV, ""); err != nil {
		return st
	}
	defer func() { _ = syscall.Unmount(defaultLKGMountDir, 0) }()
	return readLKGFromDir(filepath.Join(defaultLKGMountDir, "axonwall-lkg"))
}

func readLKGFromDir(dir string) LKGBootState {
	var st LKGBootState
	if raw, err := os.ReadFile(filepath.Join(dir, "nftables.conf")); err == nil && len(raw) > 0 {
		st.NftablesScript = string(raw)
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "interfaces.json")); err == nil {
		_ = json.Unmarshal(raw, &st.Interfaces)
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "routes.json")); err == nil {
		_ = json.Unmarshal(raw, &st.Routes)
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "vrrp.json")); err == nil {
		var v EdgeVrrpSpec
		if json.Unmarshal(raw, &v) == nil {
			st.Vrrp = &v
		}
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "dhcp-fallback.json")); err == nil {
		var d EdgeDhcpServerSpec
		if json.Unmarshal(raw, &d) == nil {
			st.DhcpFallback = &d
		}
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "edge-vault.json")); err == nil {
		var ev EdgeVaultPolicy
		if json.Unmarshal(raw, &ev) == nil {
			st.EdgeVault = &ev
		}
	}
	return st
}

func detectCidataDevice() string {
	for _, cand := range []string{
		"/dev/disk/by-label/CIDATA",
		"/dev/disk/by-label/cidata",
		"/dev/disk/by-partlabel/cidata",
		"/dev/disk/by-partlabel/CIDATA",
	} {
		if resolved, err := filepath.EvalSymlinks(cand); err == nil {
			if st, sErr := os.Stat(resolved); sErr == nil && !st.IsDir() {
				return resolved
			}
		}
	}
	if out := blkidListFn(); out != "" {
		matches := parseBlkidLabelMatches(out, map[string]bool{"CIDATA": true})
		if len(matches) > 0 {
			return matches[0]
		}
	}
	return ""
}

func writeAtomicFile(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}
