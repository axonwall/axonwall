package engine

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestValidateAPIListenAddr(t *testing.T) {
	for _, bad := range []string{"0.0.0.0:8443", "[::]:8443", ":8443", "10.0.0.1:99999", "not-an-addr"} {
		if _, _, err := ValidateAPIListenAddr(bad, false); err == nil {
			t.Fatalf("expected error for %q with allowAny=false", bad)
		}
	}
	host, port, err := ValidateAPIListenAddr("0.0.0.0:8443", true)
	if err != nil || host != "0.0.0.0" || port != 8443 {
		t.Fatalf("expected wildcard accepted with allowAny=true, got %q %d %v", host, port, err)
	}
	host, port, err = ValidateAPIListenAddr("10.0.0.1:8443", false)
	if err != nil || host != "10.0.0.1" || port != 8443 {
		t.Fatalf("expected LAN IP accepted, got %q %d %v", host, port, err)
	}
}

func TestUkiConfigCompileAndNetlinkCompatibility(t *testing.T) {
	cfg := UkiDesiredConfig{
		WanInterface: "eth0",
		LanInterface: "eth1",
		PortForwards: []UkiPortForwardRule{
			{Proto: "tcp", WanPort: 443, TargetIP: "10.0.0.10", TargetPort: 443, Comment: "web"},
		},
		Firewall: UkiFirewallSpec{
			Rules: []UkiFilterRule{
				{Action: "accept", InInterface: "eth1", Proto: "tcp", DstPort: 22, Comment: "lan-ssh"},
			},
		},
	}
	script, err := CompileUkiFirewallNft(cfg, 8443)
	if err != nil {
		t.Fatalf("CompileUkiFirewallNft failed: %v", err)
	}
	if !strings.Contains(script, "dnat ip to 10.0.0.10:443") || !strings.Contains(script, "oifname \"eth0\" masquerade") {
		t.Fatalf("unexpected compiled nftables script:\n%s", script)
	}
	if strings.Contains(script, "tcp dport 8443") {
		t.Fatalf("expected WAN-facing script NOT to auto-open 8443 globally:\n%s", script)
	}
	if _, err := CompileNftScriptToNetlinkBatch(script); err != nil {
		t.Fatalf("compiled script must parse via CompileNftScriptToNetlinkBatch: %v\n%s", err, script)
	}

	// Verify IPv4 and IPv6 CIDR formatting across input apiAllowCidrs and forward src/dst rules.
	cfgCIDR := UkiDesiredConfig{
		WanInterface: "eth0",
		LanInterface: "eth1",
		Firewall: UkiFirewallSpec{
			APIAllowCIDRs: []string{"10.0.0.0/24", "fd00::/64"},
			Rules: []UkiFilterRule{
				{Action: "accept", SrcCIDR: "192.168.1.0/24", DstCIDR: "10.0.0.5", Proto: "tcp", DstPort: 443},
				{Action: "drop", SrcCIDR: "2001:db8::/32", DstCIDR: "fd00::1"},
			},
		},
	}
	cidrScript, err := CompileUkiFirewallNft(cfgCIDR, 8443)
	if err != nil {
		t.Fatalf("CompileUkiFirewallNft CIDR failed: %v", err)
	}
	for _, want := range []string{
		"ip saddr 10.0.0.0/24 tcp dport 8443 accept",
		"ip6 saddr fd00::/64 tcp dport 8443 accept",
		"ip saddr 192.168.1.0/24 ip daddr 10.0.0.5 tcp dport 443 accept",
		"ip6 saddr 2001:db8::/32 ip6 daddr fd00::1 drop",
	} {
		if !strings.Contains(cidrScript, want) {
			t.Fatalf("compiled script missing %q:\n%s", want, cidrScript)
		}
	}

	bad := cfg
	bad.WanInterface = "eth0; drop table"
	if _, err := CompileUkiFirewallNft(bad, 8443); err == nil {
		t.Fatal("expected injection string in wanInterface to be rejected")
	}
}

func TestUkiAPIAuthCompileCompanionsAndTunnel(t *testing.T) {
	sup := NewCompanionSupervisor(&UkiEmbeddedManifest{
		SchemaVersion: 1,
		SKU:           "sku-vm-virtio",
		Arch:          "amd64",
		Version:       "0.27.0",
		Services: []UkiCompanionServiceSpec{
			{ID: "my-metrics", Binary: "/usr/bin/my-metrics", Restart: "on-failure", AutoStart: true},
		},
	})
	defer sup.Stop()
	api := NewUkiAPIServer(UkiAPIDeps{
		NodeID:        "zeus-standalone",
		Version:       "0.27.0",
		SkuProfile:    "sku-vm-virtio",
		APIToken:      "super-secret-uki-token",
		APIListenPort: 8443,
		Companions:    sup,
		Harvester:     NewHarvesterSensor(),
		Flows:         NewEdgeFlowStreamer(),
	})

	// 1. Unauthenticated request must return 401 with exact contract message.
	unauthRec := httptest.NewRecorder()
	api.Handler().ServeHTTP(unauthRec, httptest.NewRequest(http.MethodGet, "/api/v1/status", nil))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d (%s)", unauthRec.Code, unauthRec.Body.String())
	}
	var errBody map[string]string
	_ = json.Unmarshal(unauthRec.Body.Bytes(), &errBody)
	if errBody["error"] != ukiAuthErrMsg {
		t.Fatalf("unexpected 401 body: %s", unauthRec.Body.String())
	}

	// 2. Bearer token authorizes /api/v1/config/compile dry-run.
	compileBody := `{"wanInterface":"eth0","lanInterface":"eth1","portForwards":[{"proto":"tcp","wanPort":443,"targetIp":"10.0.0.10","targetPort":443,"comment":"web"}]}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/config/compile", bytes.NewBufferString(compileBody))
	req.Header.Set("Authorization", "Bearer super-secret-uki-token")
	rec := httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from compile, got %d (%s)", rec.Code, rec.Body.String())
	}
	var compResp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &compResp)
	if compResp["valid"] != true || !strings.Contains(compResp["nftScript"].(string), "table inet axonwall") {
		t.Fatalf("unexpected compile response: %+v", compResp)
	}

	// 3. Hub tunnel dispatch shares the same router without requiring Bearer header.
	tunnelResp := api.DispatchTunnelRequest(UkiTunnelRequest{Method: http.MethodGet, Path: "/api/v1/companions"})
	if tunnelResp.Status != http.StatusOK {
		t.Fatalf("expected 200 from tunneled companions, got %d (%s)", tunnelResp.Status, string(tunnelResp.Body))
	}
	if !strings.Contains(string(tunnelResp.Body), `"id":"my-metrics"`) {
		t.Fatalf("expected companion my-metrics in response: %s", string(tunnelResp.Body))
	}

	// 4. OpenAPI 3.1.0 served via tunnel.
	oaResp := api.DispatchTunnelRequest(UkiTunnelRequest{Method: http.MethodGet, Path: "/openapi.json"})
	if oaResp.Status != http.StatusOK || !strings.Contains(string(oaResp.Body), `"openapi":"3.1.0"`) {
		t.Fatalf("unexpected OpenAPI response: status=%d body=%s", oaResp.Status, string(oaResp.Body))
	}

	// 5. Method guards (405), unavailable engine guards (503), and malformed JSON (400).
	for _, tc := range []struct {
		method string
		path   string
		body   string
		status int
	}{
		{http.MethodPost, "/api/v1/status", "", http.StatusMethodNotAllowed},
		{http.MethodGet, "/api/v1/config/confirm", "", http.StatusMethodNotAllowed},
		{http.MethodDelete, "/api/v1/config", "", http.StatusMethodNotAllowed},
		{http.MethodGet, "/api/v1/firewall/block", "", http.StatusMethodNotAllowed},
		{http.MethodPost, "/api/v1/config/rollback", "", http.StatusServiceUnavailable},
		{http.MethodPut, "/api/v1/interfaces", `{}`, http.StatusServiceUnavailable},
		{http.MethodPut, "/api/v1/wireguard", `{}`, http.StatusServiceUnavailable},
		{http.MethodPost, "/api/v1/ha/promote", `{}`, http.StatusServiceUnavailable},
		{http.MethodPost, "/api/v1/kexec", `{}`, http.StatusServiceUnavailable},
		{http.MethodGet, "/api/v1/nftables", "", http.StatusServiceUnavailable},
		{http.MethodPut, "/api/v1/config", `{bad-json`, http.StatusBadRequest},
		{http.MethodPost, "/api/v1/companions", `{bad-json`, http.StatusBadRequest},
	} {
		r := api.DispatchTunnelRequest(UkiTunnelRequest{Method: tc.method, Path: tc.path, Body: json.RawMessage(tc.body)})
		if r.Status != tc.status {
			t.Fatalf("%s %s: got status %d, want %d (%s)", tc.method, tc.path, r.Status, tc.status, string(r.Body))
		}
	}

	// 6. Confirm clears an armed confirm timer (requires non-nil Nft engine).
	confirmAPI := NewUkiAPIServer(UkiAPIDeps{NodeID: "confirm-test", APIToken: "tok", Nft: NewNftablesEngine()})
	defer func() { _ = confirmAPI.Shutdown(t.Context()) }()
	confirmAPI.armConfirmTimer(&UkiDesiredConfig{ConfirmTimeoutSec: 30})
	getConfirmPending := func() bool {
		stResp := confirmAPI.DispatchTunnelRequest(UkiTunnelRequest{Method: http.MethodGet, Path: "/api/v1/status"})
		var st map[string]any
		_ = json.Unmarshal(stResp.Body, &st)
		pending, _ := st["confirmPending"].(bool)
		return pending
	}
	if !getConfirmPending() {
		t.Fatal("expected confirmPending=true while confirm timer is armed")
	}
	if cr := confirmAPI.DispatchTunnelRequest(UkiTunnelRequest{Method: http.MethodPost, Path: "/api/v1/config/confirm"}); cr.Status != http.StatusOK {
		t.Fatalf("config/confirm failed: %d %s", cr.Status, string(cr.Body))
	}
	if getConfirmPending() {
		t.Fatal("expected confirmPending=false after confirm")
	}
}

func TestUkiAPIMutualTLS(t *testing.T) {
	dir := t.TempDir()
	caCert, caKey := writeSelfSignedCA(t, dir)
	srvCertPath, srvKeyPath := writeLeafCert(t, dir, "server", caCert, caKey, []net.IP{net.ParseIP("127.0.0.1")})
	cliCertPath, cliKeyPath := writeLeafCert(t, dir, "client", caCert, caKey, nil)
	caPath := filepath.Join(dir, "ca.pem")

	api := NewUkiAPIServer(UkiAPIDeps{
		NodeID:            "mtls-uki",
		Version:           "0.27.0",
		RequireClientCert: true,
		AllowedClientCNs:  []string{"client"},
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	if err := api.StartTLS(addr, srvCertPath, srvKeyPath, caPath, false); err != nil {
		t.Fatalf("StartTLS failed: %v", err)
	}
	defer func() { _ = api.Shutdown(t.Context()) }()

	caPEM, _ := os.ReadFile(caPath)
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	cliPair, err := tls.LoadX509KeyPair(cliCertPath, cliKeyPath)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, Certificates: []tls.Certificate{cliPair}},
		},
	}
	resp, err := client.Get("https://" + addr + "/api/v1/status")
	if err != nil {
		t.Fatalf("mTLS GET failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 with valid mTLS client cert, got %d", resp.StatusCode)
	}
}

func writeSelfSignedCA(t *testing.T, dir string) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	_ = os.WriteFile(filepath.Join(dir, "ca.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	return cert, key
}

func writeLeafCert(t *testing.T, dir, name string, ca *x509.Certificate, caKey *ecdsa.PrivateKey, ips []net.IP) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: name},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		IPAddresses:  ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, _ := x509.MarshalECPrivateKey(key)
	certPath := filepath.Join(dir, name+".crt")
	keyPath := filepath.Join(dir, name+".key")
	_ = os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	_ = os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600)
	return certPath, keyPath
}
