package engine

import (
	"net"
	"testing"
	"time"
)

func TestEdgeDhcpServerFailoverAndOfferAck(t *testing.T) {
	srv := NewEdgeDhcpServer(EdgeDhcpServerSpec{
		Mode:             "hub-failover",
		Interface:        "eth1",
		ServerIP:         "10.46.49.1",
		RangeStart:       "10.46.49.150",
		RangeEnd:         "10.46.49.239",
		Gateway:          "10.46.49.1",
		DNS:              []string{"10.46.49.2", "1.1.1.1"},
		FailoverAfterSec: 90,
	})
	now := time.Now()
	srv.SetHubConnected(true)
	if srv.ShouldRespond(now.Add(120 * time.Second)) {
		t.Fatal("must stay silent while hub is connected")
	}
	srv.SetHubConnected(false)
	if srv.ShouldRespond(now.Add(30 * time.Second)) {
		t.Fatal("must wait FailoverAfterSec before answering")
	}
	if !srv.ShouldRespond(now.Add(95 * time.Second)) {
		t.Fatal("must activate after hub offline >= FailoverAfterSec")
	}

	mac, _ := net.ParseMAC("aa:bb:cc:dd:ee:01")
	disc := BuildDHCPv4Packet(dhcpMsgDiscover, 0x12345678, mac, nil, nil)
	offer, ok := srv.HandleRequest(disc)
	if !ok {
		t.Fatal("expected DHCP OFFER")
	}
	msgType, lease, err := ParseDHCPv4Packet(offer, 0x12345678)
	if err != nil || msgType != dhcpMsgOffer || lease.Gateway != "10.46.49.1" {
		t.Fatalf("unexpected offer: type=%d lease=%+v err=%v", msgType, lease, err)
	}
	req := BuildDHCPv4Packet(dhcpMsgRequest, 0x12345678, mac, lease.IP, lease.ServerIP)
	ack, ok := srv.HandleRequest(req)
	if !ok {
		t.Fatal("expected DHCP ACK")
	}
	ackType, ackLease, err := ParseDHCPv4Packet(ack, 0x12345678)
	if err != nil || ackType != dhcpMsgAck || !ackLease.IP.Equal(lease.IP) {
		t.Fatalf("unexpected ack: type=%d lease=%+v err=%v", ackType, ackLease, err)
	}
}

func TestCloudInitDhcpFallbackRoundTrip(t *testing.T) {
	raw := `#cloud-config
hostname: astro
axonwall:
  id: astro
  hub: wss://10.46.49.2:2966/ws/satellite
  dhcp_fallback:
    mode: hub-failover
    interface: eth1
    range_start: 10.46.49.150
    range_end: 10.46.49.239
    gateway: 10.46.49.1
    dns: 10.46.49.2,1.1.1.1
    failover_after_sec: 90
  interfaces:
    - name: wan
      device: eth0
      address: dhcp
      mac: "68:1d:ef:31:f4:21"
    - name: lan
      device: eth1
      address: 10.46.49.1/24
      secondary_addresses: [10.46.49.3/24]
`
	var cfg EdgeBootConfig
	if err := ApplyCloudInitUserData(&cfg, raw, t.TempDir()); err != nil {
		t.Fatalf("ApplyCloudInitUserData failed: %v", err)
	}
	if cfg.DhcpFallback == nil || cfg.DhcpFallback.Mode != "hub-failover" || cfg.DhcpFallback.FailoverAfterSec != 90 || len(cfg.DhcpFallback.DNS) != 2 {
		t.Fatalf("unexpected DhcpFallback: %+v", cfg.DhcpFallback)
	}
	if len(cfg.Interfaces) != 2 || cfg.Interfaces[0].MAC != "68:1d:ef:31:f4:21" || len(cfg.Interfaces[1].SecondaryAddresses) != 1 {
		t.Fatalf("unexpected Interfaces: %+v", cfg.Interfaces)
	}
}
