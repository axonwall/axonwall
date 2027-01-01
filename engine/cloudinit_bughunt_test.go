package engine

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteCloudInitFileRejectsSymlinkTraversal(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	cfg := &EdgeBootConfig{}

	// 1. Intermediate directory symlink inside /etc/axonwall -> outside
	if err := os.MkdirAll(filepath.Join(root, "etc"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "etc", "axonwall")); err != nil {
		t.Fatal(err)
	}
	err := writeCloudInitFile(cfg, CloudInitWriteFile{
		Path:    "/etc/axonwall/escaped.conf",
		Content: "secret=1\n",
	}, root)
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "symlink") {
		t.Fatalf("expected intermediate dir symlink error, got %v", err)
	}
	if _, serr := os.Stat(filepath.Join(outside, "escaped.conf")); !os.IsNotExist(serr) {
		t.Fatalf("symlink traversal wrote outside rootDir")
	}

	// 2. Terminal file symlink -> outside file
	root2 := t.TempDir()
	outsideFile := filepath.Join(outside, "victim.conf")
	_ = os.WriteFile(outsideFile, []byte("original"), 0644)
	if err := os.MkdirAll(filepath.Join(root2, "etc", "axonwall"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(root2, "etc", "axonwall", "victim.conf")); err != nil {
		t.Fatal(err)
	}
	err = writeCloudInitFile(cfg, CloudInitWriteFile{
		Path:    "/etc/axonwall/victim.conf",
		Content: "overwritten",
	}, root2)
	if err == nil {
		t.Fatal("expected terminal file symlink write to fail")
	}
	got, _ := os.ReadFile(outsideFile)
	if string(got) != "original" {
		t.Fatalf("expected terminal symlink target unchanged, got %q", string(got))
	}

	// 3. Normal file write succeeds
	if err := writeCloudInitFile(cfg, CloudInitWriteFile{
		Path:        "/etc/axonwall/good.conf",
		Content:     "ok=1\n",
		Permissions: "0600",
	}, root2); err != nil {
		t.Fatalf("expected safe writeCloudInitFile to succeed, got %v", err)
	}
}

func TestSetForwardingChecksIPv6Errors(t *testing.T) {
	// IPv6 directory missing -> succeeds cleanly (IPv6 disabled kernel)
	proc1 := t.TempDir()
	v4 := filepath.Join(proc1, "net", "ipv4", "ip_forward")
	if err := os.MkdirAll(filepath.Dir(v4), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(v4, []byte("0\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := SetForwarding(proc1, true); err != nil {
		t.Fatalf("expected SetForwarding to succeed when ipv6 proc path does not exist, got %v", err)
	}

	// IPv6 file present as a directory (unwritable regardless of euid) -> error propagated
	proc2 := t.TempDir()
	v4_2 := filepath.Join(proc2, "net", "ipv4", "ip_forward")
	v6_2 := filepath.Join(proc2, "net", "ipv6", "conf", "all", "forwarding")
	_ = os.MkdirAll(filepath.Dir(v4_2), 0755)
	_ = os.WriteFile(v4_2, []byte("0\n"), 0644)
	_ = os.MkdirAll(v6_2, 0755) // directory instead of file -> EISDIR on write even for root
	if err := SetForwarding(proc2, true); err == nil {
		t.Fatal("expected SetForwarding to return error when IPv6 forwarding path exists but fails write")
	}
}

func TestMergeInterfaceSpecsPreservesMultiIPOnSameDevice(t *testing.T) {
	base := mergeInterfaceSpecs(nil, []EdgeInterfaceSpec{
		{Name: "wan", Device: "eth0", Address: "dhcp", Enabled: true},
		{Name: "lan", Device: "eth1", Address: "10.11.5.3/24", Enabled: true},
	})
	merged := mergeInterfaceSpecs(base, []EdgeInterfaceSpec{
		{Name: "lan-vip4", Device: "eth1", Address: "10.11.5.1/24", Enabled: true},
	})
	if len(merged) != 3 {
		t.Fatalf("expected 3 interfaces (wan, lan, lan-vip4), got %d: %+v", len(merged), merged)
	}
	// Updating an existing named interface still replaces it
	updated := mergeInterfaceSpecs(merged, []EdgeInterfaceSpec{
		{Name: "lan", Device: "eth1", Address: "10.11.5.4/24", Enabled: true},
	})
	if len(updated) != 3 || updated[1].Address != "10.11.5.4/24" {
		t.Fatalf("expected named interface update in-place, got %+v", updated)
	}
}

func TestCloudInitConsolidatedSectionsCertsAndNetplan(t *testing.T) {
	root := t.TempDir()
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte("AXONWALL_SLOT=B\n"))
	_ = zw.Close()
	gzB64 := base64.StdEncoding.EncodeToString(gz.Bytes())

	yamlSeed := `#cloud-config
axonwall:
  vrrp:
    enabled: yes
    vrid: 42
    interface: eth1
    virtual_ips:
      - 10.10.0.1/24
      - 10.10.0.2/24
    priority: 150
    nopreempt: true
  dhcp_fallback:
    mode: hub-failover
    dns: [1.1.1.1, 9.9.9.9]
  hub: wss://hub.example:2966/ws/satellite
  client_cert: |
    CERT-BODY
  client_key: |
    KEY-BODY
write_files:
  - path: /etc/axonwall/slot.env
    encoding: gz+b64
    content: ` + gzB64 + `
`
	var cfg EdgeBootConfig
	if err := ApplyCloudInitUserData(&cfg, yamlSeed, root); err != nil {
		t.Fatalf("ApplyCloudInitUserData(yaml): %v", err)
	}
	if cfg.Vrrp == nil || !cfg.Vrrp.Enabled || cfg.Vrrp.VRID != 42 || cfg.Vrrp.Priority != 150 || !cfg.Vrrp.NoPreempt || len(cfg.Vrrp.VirtualIPs) != 2 {
		t.Fatalf("unexpected VRRP parsed: %+v", cfg.Vrrp)
	}
	if cfg.DhcpFallback == nil || cfg.DhcpFallback.Mode != "hub-failover" || len(cfg.DhcpFallback.DNS) != 2 {
		t.Fatalf("unexpected DhcpFallback parsed: %+v", cfg.DhcpFallback)
	}
	if cfg.HubURL != "wss://hub.example:2966/ws/satellite" || cfg.UkiSlot != "B" {
		t.Fatalf("expected hub and gz+b64 slot parsed, got hub=%q slot=%q", cfg.HubURL, cfg.UkiSlot)
	}
	for _, rel := range []string{"etc/axonwall/certs/satellite.crt", "etc/axonwall/certs/satellite.key"} {
		if _, err := os.Stat(filepath.Join(root, rel)); err != nil {
			t.Fatalf("expected %s written: %v", rel, err)
		}
	}

	// JSON bare "key"/"cert" must not write satellite cert files; explicit client_cert_pem must.
	jsonRoot := t.TempDir()
	var jsonCfg EdgeBootConfig
	if err := applyCloudInitJSON(&jsonCfg, `{"key":"ignored","cert":"ignored","client_cert_pem":"JSON-CERT","vrrp":{"enabled":true,"vrid":7}}`, jsonRoot); err != nil {
		t.Fatalf("applyCloudInitJSON: %v", err)
	}
	if _, err := os.Stat(filepath.Join(jsonRoot, "etc/axonwall/certs/satellite.key")); !os.IsNotExist(err) {
		t.Fatalf("bare JSON 'key' must not write satellite.key")
	}
	if _, err := os.Stat(filepath.Join(jsonRoot, "etc/axonwall/certs/satellite.crt")); err != nil {
		t.Fatalf("expected client_cert_pem written: %v", err)
	}
	if jsonCfg.Vrrp == nil || !jsonCfg.Vrrp.Enabled || jsonCfg.Vrrp.VRID != 7 {
		t.Fatalf("unexpected JSON VRRP: %+v", jsonCfg.Vrrp)
	}

	// IMDS YAML must ignore vrrp and dhcp_fallback sections.
	imdsCfg := EdgeBootConfig{CloudInitSource: "imds-ec2"}
	if err := ApplyCloudInitUserData(&imdsCfg, yamlSeed, t.TempDir()); err != nil {
		t.Fatalf("ApplyCloudInitUserData(imds): %v", err)
	}
	if imdsCfg.Vrrp != nil || imdsCfg.DhcpFallback != nil || imdsCfg.HubURL != "" {
		t.Fatalf("IMDS must ignore vrrp/dhcp_fallback/hub, got %+v", imdsCfg)
	}

	// Netplan v2 inline addresses preserve secondary IPv4 and IPv6 consistently with list form.
	ifaces, _ := ParseCloudInitNetworkConfig("version: 2\nethernets:\n  eth0:\n    addresses: [10.0.0.1/24, 10.0.0.2/24, fd00::1/64]\n")
	if len(ifaces) != 1 || ifaces[0].Address != "10.0.0.1/24" || len(ifaces[0].SecondaryAddresses) != 1 || ifaces[0].SecondaryAddresses[0] != "10.0.0.2/24" || ifaces[0].IPv6Address != "fd00::1/64" {
		t.Fatalf("unexpected Netplan v2 inline addresses: %+v", ifaces)
	}
}
