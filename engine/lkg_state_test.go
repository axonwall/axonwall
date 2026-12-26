package engine

import (
	"encoding/json"
	"testing"
)

func TestLKGStateRoundTripAndSHA256Dedup(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AXONWALL_LKG_DIR", dir)
	lkgMu.Lock()
	lkgHashCache = make(map[string]string)
	lkgMu.Unlock()

	ifaces := []EdgeInterfaceSpec{
		{Name: "wan", Device: "eth0", Address: "dhcp", MAC: "68:1d:ef:31:f4:21", Enabled: true},
		{Name: "lan", Device: "eth1", Address: "10.46.49.1/24", SecondaryAddresses: []string{"10.46.49.3/24"}, Enabled: true},
	}
	raw, _ := json.Marshal(ifaces)
	if err := SaveLKGComponent("interfaces.json", raw); err != nil {
		t.Fatalf("SaveLKGComponent failed: %v", err)
	}
	// Duplicate save with identical bytes must be a no-op.
	if err := SaveLKGComponent("interfaces.json", raw); err != nil {
		t.Fatalf("duplicate SaveLKGComponent failed: %v", err)
	}
	if err := SaveLKGComponent("nftables.conf", []byte("table inet axonwall {}\n")); err != nil {
		t.Fatalf("SaveLKGComponent nft failed: %v", err)
	}
	st := LoadLKGBootState()
	if len(st.Interfaces) != 2 || st.Interfaces[0].MAC != "68:1d:ef:31:f4:21" {
		t.Fatalf("unexpected LKG interfaces: %+v", st.Interfaces)
	}
	if st.NftablesScript != "table inet axonwall {}\n" {
		t.Fatalf("unexpected LKG nftables: %q", st.NftablesScript)
	}
}
