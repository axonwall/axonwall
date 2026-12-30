package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type mockQgaProvider struct {
	hostname     string
	freezeStatus string
	shutdownMode string
}

func (m *mockQgaProvider) Hostname() (string, error) { return m.hostname, nil }
func (m *mockQgaProvider) OSInfo(version string) GuestOSInfo {
	return GuestOSInfo{
		ID:            "eluvixos",
		Name:          "EluvixOS Edge UKI",
		PrettyName:    "EluvixOS Zero-Shell Edge UKI " + version,
		Version:       version,
		VersionID:     version,
		Variant:       "Zero-Shell Edge NGFW UKI",
		VariantID:     "edge-uki",
		KernelRelease: "6.12.15",
		KernelVersion: "#1 SMP",
		Machine:       runtime.GOARCH,
	}
}
func (m *mockQgaProvider) NetworkInterfaces() ([]GuestNetworkInterface, error) {
	return []GuestNetworkInterface{
		{
			Name:            "eth0",
			HardwareAddress: "52:54:00:12:34:56",
			IPAddresses: []GuestIPAddress{
				{IPAddress: "10.80.0.204", IPAddressType: "ipv4", Prefix: 24},
			},
			Statistics: &GuestNetworkInterfaceStats{RxBytes: 1024, TxBytes: 2048},
		},
	}, nil
}
func (m *mockQgaProvider) FSInfo() ([]GuestFSInfo, error) {
	return []GuestFSInfo{{Name: "/dev/vda1", Mountpoint: "/boot/efi", Type: "vfat", TotalBytes: 1000, UsedBytes: 200}}, nil
}
func (m *mockQgaProvider) FreezeStatus() string {
	if m.freezeStatus == "" {
		return "thawed"
	}
	return m.freezeStatus
}
func (m *mockQgaProvider) Freeze() (int, error) {
	m.freezeStatus = "frozen"
	return 1, nil
}
func (m *mockQgaProvider) Thaw() (int, error) {
	m.freezeStatus = "thawed"
	return 1, nil
}
func (m *mockQgaProvider) Shutdown(mode string) error {
	m.shutdownMode = mode
	return nil
}

func TestQgaProtocol_CoreAndSecurityCommands(t *testing.T) {
	mock := &mockQgaProvider{hostname: "suzuki"}
	h := NewQgaHandler("0.31.0", mock)

	// guest-sync-delimited prepends 0xFF
	resp := h.HandleLine([]byte(`{"execute":"guest-sync-delimited","arguments":{"id":4242}}`))
	if len(resp) == 0 || resp[0] != 0xff || !bytes.Contains(resp[1:], []byte(`"return":4242`)) {
		t.Fatalf("unexpected guest-sync-delimited response: %q", resp)
	}

	// guest-sync returns plain JSON
	resp = h.HandleLine([]byte(`{"execute":"guest-sync","arguments":{"id":77}}`))
	if string(resp) != "{\"return\":77}\n" {
		t.Fatalf("unexpected guest-sync response: %q", resp)
	}

	// guest-ping
	resp = h.HandleLine([]byte(`{"execute":"guest-ping"}`))
	if string(resp) != "{\"return\":{}}\n" {
		t.Fatalf("unexpected guest-ping response: %q", resp)
	}

	// guest-info advertises guest-exec disabled
	resp = h.HandleLine([]byte(`{"execute":"guest-info"}`))
	var infoWrap struct {
		Return GuestInfoResponse `json:"return"`
	}
	if err := json.Unmarshal(resp, &infoWrap); err != nil {
		t.Fatalf("unmarshal guest-info: %v", err)
	}
	if infoWrap.Return.Version != "0.31.0" {
		t.Fatalf("guest-info version = %q, want 0.31.0", infoWrap.Return.Version)
	}
	foundExecDisabled := false
	foundNetEnabled := false
	for _, cmd := range infoWrap.Return.SupportedCommands {
		if cmd.Name == "guest-exec" && !cmd.Enabled {
			foundExecDisabled = true
		}
		if cmd.Name == "guest-network-get-interfaces" && cmd.Enabled {
			foundNetEnabled = true
		}
	}
	if !foundExecDisabled || !foundNetEnabled {
		t.Fatalf("guest-info missing expected flags: execDisabled=%v netEnabled=%v", foundExecDisabled, foundNetEnabled)
	}

	// hostname & osinfo
	if got := string(h.HandleLine([]byte(`{"execute":"guest-get-host-name"}`))); !strings.Contains(got, `"host-name":"suzuki"`) {
		t.Fatalf("unexpected hostname response: %q", got)
	}
	if got := string(h.HandleLine([]byte(`{"execute":"guest-get-osinfo"}`))); !strings.Contains(got, `"variant-id":"edge-uki"`) {
		t.Fatalf("unexpected osinfo response: %q", got)
	}

	// interfaces, time, timezone, users, fsinfo
	if got := string(h.HandleLine([]byte(`{"execute":"guest-network-get-interfaces"}`))); !strings.Contains(got, `"10.80.0.204"`) {
		t.Fatalf("unexpected interfaces response: %q", got)
	}
	if got := string(h.HandleLine([]byte(`{"execute":"guest-get-time"}`))); !strings.Contains(got, `"return":`) {
		t.Fatalf("unexpected get-time response: %q", got)
	}
	if got := string(h.HandleLine([]byte(`{"execute":"guest-get-timezone"}`))); !strings.Contains(got, `"zone":"UTC"`) {
		t.Fatalf("unexpected timezone response: %q", got)
	}
	if got := string(h.HandleLine([]byte(`{"execute":"guest-get-users"}`))); got != "{\"return\":[]}\n" {
		t.Fatalf("unexpected users response: %q", got)
	}
	if got := string(h.HandleLine([]byte(`{"execute":"guest-get-fsinfo"}`))); !strings.Contains(got, `"/boot/efi"`) {
		t.Fatalf("unexpected fsinfo response: %q", got)
	}

	// fsfreeze cycle
	if got := string(h.HandleLine([]byte(`{"execute":"guest-fsfreeze-status"}`))); got != "{\"return\":\"thawed\"}\n" {
		t.Fatalf("unexpected freeze status: %q", got)
	}
	if got := string(h.HandleLine([]byte(`{"execute":"guest-fsfreeze-freeze"}`))); got != "{\"return\":1}\n" {
		t.Fatalf("unexpected freeze response: %q", got)
	}
	if got := string(h.HandleLine([]byte(`{"execute":"guest-fsfreeze-status"}`))); got != "{\"return\":\"frozen\"}\n" {
		t.Fatalf("unexpected freeze status after freeze: %q", got)
	}
	if got := string(h.HandleLine([]byte(`{"execute":"guest-fsfreeze-thaw"}`))); got != "{\"return\":1}\n" {
		t.Fatalf("unexpected thaw response: %q", got)
	}

	// guest-shutdown returns nil on valid mode, error on invalid mode
	if resp := h.HandleLine([]byte(`{"execute":"guest-shutdown","arguments":{"mode":"reboot"}}`)); resp != nil {
		t.Fatalf("expected nil response on guest-shutdown, got %q", resp)
	}
	if mock.shutdownMode != "reboot" {
		t.Fatalf("shutdownMode = %q, want reboot", mock.shutdownMode)
	}
	if got := string(h.HandleLine([]byte(`{"execute":"guest-shutdown","arguments":{"mode":"bogus"}}`))); !strings.Contains(got, `"GenericError"`) {
		t.Fatalf("expected GenericError on bogus shutdown mode, got %q", got)
	}

	// Zero-Shell hardening: exec & file commands rejected with CommandDisabled
	for _, disabled := range []string{"guest-exec", "guest-exec-status", "guest-file-open", "guest-file-write", "guest-set-user-password"} {
		got := string(h.HandleLine([]byte(`{"execute":"` + disabled + `"}`)))
		if !strings.Contains(got, `"CommandDisabled"`) {
			t.Fatalf("expected CommandDisabled for %s, got %q", disabled, got)
		}
	}

	// Unknown command returns CommandNotFound
	if got := string(h.HandleLine([]byte(`{"execute":"guest-nonexistent"}`))); !strings.Contains(got, `"CommandNotFound"`) {
		t.Fatalf("expected CommandNotFound, got %q", got)
	}
}

func TestServeQgaStream_SentinelResetAndMultipleCommands(t *testing.T) {
	mock := &mockQgaProvider{hostname: "kabuki"}
	h := NewQgaHandler("0.31.0", mock)

	// Simulate garbage bytes before 0xFF sync delimiter followed by delimited sync and ping.
	input := append([]byte("partial-garbage"), 0xff)
	input = append(input, []byte("{\"execute\":\"guest-sync-delimited\",\"arguments\":{\"id\":99}}\n")...)
	input = append(input, []byte("{\"execute\":\"guest-ping\"}\n")...)

	var out bytes.Buffer
	rw := struct {
		io.Reader
		io.Writer
	}{
		Reader: bytes.NewReader(input),
		Writer: &out,
	}

	err := ServeQgaStream(context.Background(), rw, h)
	if err != io.EOF {
		t.Fatalf("expected io.EOF, got %v", err)
	}
	want := "\xff{\"return\":99}\n{\"return\":{}}\n"
	if out.String() != want {
		t.Fatalf("stream output = %q, want %q", out.String(), want)
	}
	if h.RequestsHandled() != 2 {
		t.Fatalf("RequestsHandled = %d, want 2", h.RequestsHandled())
	}
}

func TestDiscoverVirtioQgaPort(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux-only")
	}
	tmp := t.TempDir()
	sysDir := filepath.Join(tmp, "sys", "class", "virtio-ports")
	devDir := filepath.Join(tmp, "dev")
	if err := os.MkdirAll(filepath.Join(sysDir, "vport1p1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(devDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sysDir, "vport1p1", "name"), []byte("org.qemu.guest_agent.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(devDir, "vport1p1"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := DiscoverVirtioQgaPort(sysDir, devDir)
	if err != nil {
		t.Fatalf("DiscoverVirtioQgaPort failed: %v", err)
	}
	want := filepath.Join(devDir, "vport1p1")
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	linkTarget, err := os.Readlink(filepath.Join(devDir, "virtio-ports", DefaultVirtioQgaPortName))
	if err != nil {
		t.Fatalf("expected symlink to be created: %v", err)
	}
	if linkTarget != "../vport1p1" {
		t.Fatalf("symlink target = %q, want ../vport1p1", linkTarget)
	}
}
