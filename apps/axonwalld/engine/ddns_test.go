package engine

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDDNSClientHardening(t *testing.T) {
	var targetHits int
	targetSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits++
		w.WriteHeader(http.StatusOK)
	}))
	defer targetSrv.Close()

	redirSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL+"/redirected", http.StatusFound)
	}))
	defer redirSrv.Close()

	// Audit D5: plaintext http:// customUpdateUrl is rejected at config time.
	dm := NewDdnsManager()
	if err := dm.ApplyConfigJSON([]byte(`{"enabled": true, "entries": [
		{"provider": "custom", "hostname": "host.example.com", "customUpdateUrl": "http://example.com/hook", "enabled": true}
	]}`)); err == nil || !strings.Contains(err.Error(), "https://") {
		t.Fatalf("expected ApplyConfigJSON to reject plaintext http:// URL, got %v", err)
	}
	if err := dm.ApplyConfigJSON([]byte(`{"enabled": true, "entries": [
		{"provider": "custom", "hostname": "host.example.com", "customUpdateUrl": "http://127.0.0.1/hook", "enabled": true}
	]}`)); err == nil || !strings.Contains(err.Error(), "https://") {
		t.Fatalf("expected default DdnsManager to reject http:// loopback URL at config time, got %v", err)
	}

	// Default DdnsManager blocks https:// loopback and https:// IMDS at request time.
	if err := dm.ApplyConfigJSON([]byte(fmt.Sprintf(`{"enabled": true, "entries": [
		{"provider": "custom", "hostname": "host.example.com", "customUpdateUrl": %q, "enabled": true}
	]}`, targetSrv.URL+"/hook"))); err != nil {
		t.Fatalf("ApplyConfigJSON: %v", err)
	}
	st := dm.TriggerSyncNow()
	if targetHits != 0 {
		t.Fatalf("expected default DdnsManager to block 127.0.0.1, got %d hits", targetHits)
	}
	if !strings.Contains(st.Entries[0].LastStatusMsg, "Webhook error:") {
		t.Fatalf("expected error status on blocked loopback, got %q", st.Entries[0].LastStatusMsg)
	}

	if err := dm.ApplyConfigJSON([]byte(`{"enabled": true, "entries": [
		{"provider": "custom", "hostname": "host.example.com", "customUpdateUrl": "https://169.254.169.254/latest/meta-data/", "enabled": true}
	]}`)); err != nil {
		t.Fatalf("ApplyConfigJSON IMDS: %v", err)
	}
	stIMDS := dm.TriggerSyncNow()
	if !strings.Contains(stIMDS.Entries[0].LastStatusMsg, "Webhook error:") {
		t.Fatalf("expected IMDS target to fail, got %q", stIMDS.Entries[0].LastStatusMsg)
	}

	// Even with loopback enabled for test, redirects must be refused and not followed.
	dm.SetAllowLoopbackForTest(true)
	pool := x509.NewCertPool()
	pool.AddCert(redirSrv.Certificate())
	pool.AddCert(targetSrv.Certificate())
	dm.mu.Lock()
	dm.httpTransport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}
	dm.mu.Unlock()

	if err := dm.ApplyConfigJSON([]byte(fmt.Sprintf(`{"enabled": true, "entries": [
		{"provider": "custom", "hostname": "host.example.com", "customUpdateUrl": %q, "enabled": true}
	]}`, redirSrv.URL))); err != nil {
		t.Fatalf("ApplyConfigJSON redirect: %v", err)
	}
	stRedir := dm.TriggerSyncNow()
	if targetHits != 0 {
		t.Fatalf("expected redirect target not to be reached, got %d hits", targetHits)
	}
	if !strings.Contains(stRedir.Entries[0].LastStatusMsg, "HTTP 302") {
		t.Fatalf("expected unfollowed 302 failure status, got %q", stRedir.Entries[0].LastStatusMsg)
	}
}
