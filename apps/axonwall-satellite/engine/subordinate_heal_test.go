//go:build linux

package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

func TestParseProcNetRoutes(t *testing.T) {
	sample := "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n" +
		"eth0\t00000000\t010010AC\t0003\t0\t0\t0\t00000000\t0\t0\t0\n" +
		"eth1\t00050B0A\t00000000\t0001\t0\t0\t0\t00FFFFFF\t0\t0\t0\n" +
		"eth1\t00070B0A\t02050B0A\t0003\t0\t0\t0\t00FFFFFF\t0\t0\t0\n"

	routes := ParseProcNetRoutes(sample)
	if len(routes) != 3 {
		t.Fatalf("expected 3 routes, got %d", len(routes))
	}
	if routes[0].Destination != "default" || routes[0].Gateway != "172.16.0.1" || routes[0].Device != "eth0" {
		t.Fatalf("unexpected default route: %+v", routes[0])
	}
	if routes[1].Destination != "10.11.5.0/24" || routes[1].Device != "eth1" {
		t.Fatalf("unexpected connected route: %+v", routes[1])
	}
	if routes[2].Destination != "10.11.7.0/24" || routes[2].Gateway != "10.11.5.2" {
		t.Fatalf("unexpected return route: %+v", routes[2])
	}
}

func TestStageAndCommitUKISlotOnESP(t *testing.T) {
	espRoot := t.TempDir()
	oldBootDir := filepath.Join(espRoot, "EFI", "BOOT")
	if err := os.MkdirAll(oldBootDir, 0o755); err != nil {
		t.Fatal(err)
	}
	oldBytes := []byte("OLD-KNOWN-GOOD-UKI")
	if err := os.WriteFile(filepath.Join(oldBootDir, "BOOTX64.EFI"), oldBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	newBytes := []byte("NEW-SIGNED-UKI-SLOT-B")
	sum := sha256.Sum256(newBytes)
	expectedSha := hex.EncodeToString(sum[:])

	srcImg := filepath.Join(t.TempDir(), "new-edge.efi")
	if err := os.WriteFile(srcImg, newBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	staged, slot, err := stageVerifiedUKIOnESPWithRoot(srcImg, expectedSha, "B", espRoot)
	if err != nil || !staged || slot != "B" {
		t.Fatalf("expected stage success for slot B, got staged=%v slot=%q err=%v", staged, slot, err)
	}

	// Before COMMIT_UKI_SLOT, /EFI/BOOT/BOOTX64.EFI MUST still be the old known-good image
	// so a hardware watchdog reset during kexec boots the untouched fallback.
	liveBoot, err := os.ReadFile(filepath.Join(oldBootDir, "BOOTX64.EFI"))
	if err != nil || string(liveBoot) != string(oldBytes) {
		t.Fatalf("BOOTX64.EFI was overwritten prematurely before post-kexec confirmation")
	}

	// Simulate post-kexec mTLS COMMIT_UKI_SLOT
	res, err := commitPendingUKISlotWithRoot(espRoot, "amd64")
	if err != nil || !res.Committed || res.Slot != "B" {
		t.Fatalf("expected commit success, got res=%+v err=%v", res, err)
	}

	promotedBoot, err := os.ReadFile(filepath.Join(oldBootDir, "BOOTX64.EFI"))
	if err != nil || string(promotedBoot) != string(newBytes) {
		t.Fatalf("BOOTX64.EFI was not promoted after commit")
	}
	rollbackBoot, err := os.ReadFile(filepath.Join(espRoot, "EFI", "axonwall", "rollback.efi"))
	if err != nil || string(rollbackBoot) != string(oldBytes) {
		t.Fatalf("rollback.efi did not preserve previous known-good UKI")
	}
}

func TestNetlinkCompilerSupportsIp6HoplimitNdpRule(t *testing.T) {
	script := `flush ruleset
table inet axonwall {
  chain input {
    type filter hook input priority filter; policy drop;
    ip6 hoplimit 255 icmpv6 type { nd-router-solicit, nd-router-advert, nd-neighbor-solicit, nd-neighbor-advert } accept comment "rfc4890-ndp-hoplimit-255"
    iifname "eth1" accept comment "allow-lan-control-plane"
  }
  chain forward {
    type filter hook forward priority filter; policy drop;
    iifname "eth1" oifname "eth0" accept comment "allow-lan-to-wan"
  }
}`
	batch, err := CompileNftScriptToNetlinkBatch(script)
	if err != nil {
		t.Fatalf("CompileNftScriptToNetlinkBatch rejected ip6 hoplimit 255 rule: %v", err)
	}
	if len(batch.Rules) != 6 {
		t.Fatalf("expected 6 expanded rules (4 NDP types + 2 interface rules), got %d", len(batch.Rules))
	}
}

