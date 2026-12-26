package engine

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// EdgeDhcpServerSpec configures the optional zero-disk pure-Go LAN DHCPv4 server.
type EdgeDhcpServerSpec struct {
	Mode             string   `json:"mode"` // "disabled" | "always" | "hub-failover"
	Interface        string   `json:"interface"`
	ServerIP         string   `json:"serverIp,omitempty"`
	RangeStart       string   `json:"rangeStart"`
	RangeEnd         string   `json:"rangeEnd"`
	Netmask          string   `json:"netmask,omitempty"`
	Gateway          string   `json:"gateway"`
	DNS              []string `json:"dns,omitempty"`
	LeaseSec         int      `json:"leaseSec,omitempty"`
	FailoverAfterSec int      `json:"failoverAfterSec,omitempty"`
}

// EdgeDhcpServer provides a lightweight RFC 2131 LAN DHCPv4 responder that stays
// completely in RAM (zero disk writes) and supports "hub-failover" standby mode.
type EdgeDhcpServer struct {
	mu           sync.Mutex
	spec         EdgeDhcpServerSpec
	leases       map[string]net.IP
	hubConnected atomic.Bool
	lastHubSeen  atomic.Int64
	stopCh       chan struct{}
	running      bool
}

func NewEdgeDhcpServer(spec EdgeDhcpServerSpec) *EdgeDhcpServer {
	s := &EdgeDhcpServer{
		spec:   spec,
		leases: make(map[string]net.IP),
	}
	s.lastHubSeen.Store(time.Now().Unix())
	return s
}

func (s *EdgeDhcpServer) SetHubConnected(connected bool) {
	s.hubConnected.Store(connected)
	if connected {
		s.lastHubSeen.Store(time.Now().Unix())
	}
}

// ShouldRespond reports whether the server should actively answer DHCPv4 packets now.
func (s *EdgeDhcpServer) ShouldRespond(now time.Time) bool {
	switch strings.ToLower(strings.TrimSpace(s.spec.Mode)) {
	case "always":
		return true
	case "hub-failover":
		if s.hubConnected.Load() {
			return false
		}
		after := s.spec.FailoverAfterSec
		if after <= 0 {
			after = 90
		}
		return now.Unix()-s.lastHubSeen.Load() >= int64(after)
	default:
		return false
	}
}

// AllocateIP returns a deterministic in-memory IPv4 lease inside [RangeStart..RangeEnd].
func (s *EdgeDhcpServer) AllocateIP(mac net.HardwareAddr) (net.IP, error) {
	start := ipToUint32(net.ParseIP(s.spec.RangeStart))
	end := ipToUint32(net.ParseIP(s.spec.RangeEnd))
	if start == 0 || end == 0 || end < start {
		return nil, fmt.Errorf("invalid DHCP range %s-%s", s.spec.RangeStart, s.spec.RangeEnd)
	}
	key := mac.String()
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.leases[key]; ok {
		return existing, nil
	}
	h := fnv.New32a()
	_, _ = h.Write(mac)
	span := end - start + 1
	chosen := uint32ToIP(start + (h.Sum32() % span))
	s.leases[key] = chosen
	return chosen, nil
}

// HandleRequest builds an RFC 2131 OFFER or ACK packet for a DISCOVER/REQUEST frame.
func (s *EdgeDhcpServer) HandleRequest(req []byte) ([]byte, bool) {
	if len(req) < 244 || req[0] != bootpRequest {
		return nil, false
	}
	if binary.BigEndian.Uint32(req[236:240]) != dhcpMagicCookie {
		return nil, false
	}
	msgType := extractDHCPMsgType(req[240:])
	if msgType != dhcpMsgDiscover && msgType != dhcpMsgRequest {
		return nil, false
	}
	replyType := byte(dhcpMsgOffer)
	if msgType == dhcpMsgRequest {
		replyType = dhcpMsgAck
	}
	mac := net.HardwareAddr(req[28:34])
	assigned, err := s.AllocateIP(mac)
	if err != nil {
		return nil, false
	}
	return s.buildReply(req[4:8], mac, assigned, replyType), true
}

func (s *EdgeDhcpServer) buildReply(xid []byte, mac net.HardwareAddr, yiaddr net.IP, replyType byte) []byte {
	pkt := make([]byte, 300)
	pkt[0] = bootpReply
	pkt[1] = htypeEther
	pkt[2] = 6
	copy(pkt[4:8], xid)
	copy(pkt[16:20], yiaddr.To4())
	srvIP := net.ParseIP(s.spec.ServerIP).To4()
	if srvIP == nil {
		srvIP = net.ParseIP(s.spec.Gateway).To4()
	}
	if srvIP != nil {
		copy(pkt[20:24], srvIP)
	}
	copy(pkt[28:34], mac)
	binary.BigEndian.PutUint32(pkt[236:240], dhcpMagicCookie)

	opt := 240
	pkt[opt], pkt[opt+1], pkt[opt+2] = dhcpOptMsgType, 1, replyType
	opt += 3
	if srvIP != nil {
		pkt[opt], pkt[opt+1] = dhcpOptServerID, 4
		copy(pkt[opt+2:opt+6], srvIP)
		opt += 6
	}
	lease := s.spec.LeaseSec
	if lease <= 0 {
		lease = 3600
	}
	pkt[opt], pkt[opt+1] = dhcpOptLeaseTime, 4
	binary.BigEndian.PutUint32(pkt[opt+2:opt+6], uint32(lease))
	opt += 6
	mask := net.IPMask(net.ParseIP(s.spec.Netmask).To4())
	if len(mask) != 4 {
		mask = net.CIDRMask(24, 32)
	}
	pkt[opt], pkt[opt+1] = dhcpOptSubnetMask, 4
	copy(pkt[opt+2:opt+6], mask)
	opt += 6
	if gw := net.ParseIP(s.spec.Gateway).To4(); gw != nil {
		pkt[opt], pkt[opt+1] = dhcpOptRouter, 4
		copy(pkt[opt+2:opt+6], gw)
		opt += 6
	}
	var dnsBytes []byte
	for _, d := range s.spec.DNS {
		if ip4 := net.ParseIP(strings.TrimSpace(d)).To4(); ip4 != nil {
			dnsBytes = append(dnsBytes, ip4...)
		}
	}
	if len(dnsBytes) > 0 && opt+2+len(dnsBytes)+1 < len(pkt) {
		pkt[opt], pkt[opt+1] = dhcpOptDNS, byte(len(dnsBytes))
		copy(pkt[opt+2:], dnsBytes)
		opt += 2 + len(dnsBytes)
	}
	pkt[opt] = dhcpOptEnd
	return pkt
}

func extractDHCPMsgType(opts []byte) byte {
	for i := 0; i < len(opts); {
		code := opts[i]
		if code == dhcpOptEnd {
			return 0
		}
		if code == 0 {
			i++
			continue
		}
		if i+1 >= len(opts) {
			return 0
		}
		ln := int(opts[i+1])
		if code == dhcpOptMsgType && ln == 1 && i+2 < len(opts) {
			return opts[i+2]
		}
		i += 2 + ln
	}
	return 0
}

// Start binds UDP :67 and serves DHCPv4 requests while ShouldRespond(now) is true.
func (s *EdgeDhcpServer) Start() error {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return nil
	}
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM, syscall.IPPROTO_UDP)
	if err != nil {
		s.mu.Unlock()
		return fmt.Errorf("dhcp4 server socket: %w", err)
	}
	_ = syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
	_ = syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_BROADCAST, 1)
	if iface := strings.TrimSpace(s.spec.Interface); iface != "" {
		_ = syscall.SetsockoptString(fd, syscall.SOL_SOCKET, syscall.SO_BINDTODEVICE, iface)
	}
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Port: 67}); err != nil {
		_ = syscall.Close(fd)
		s.mu.Unlock()
		return fmt.Errorf("dhcp4 server bind :67: %w", err)
	}
	s.stopCh = make(chan struct{})
	stopCh := s.stopCh
	s.running = true
	s.mu.Unlock()

	go s.serveLoop(fd, stopCh)
	slog.Info("Started RAM-only LAN DHCPv4 server", "mode", s.spec.Mode, "interface", s.spec.Interface, "range", s.spec.RangeStart+"-"+s.spec.RangeEnd)
	return nil
}

// Stop terminates the DHCPv4 listener goroutine and closes its socket.
func (s *EdgeDhcpServer) Stop() {
	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		return
	}
	s.running = false
	close(s.stopCh)
	s.mu.Unlock()
}

func (s *EdgeDhcpServer) serveLoop(fd int, stopCh <-chan struct{}) {
	defer syscall.Close(fd)
	buf := make([]byte, 1500)
	bcast := &syscall.SockaddrInet4{Port: 68, Addr: [4]byte{255, 255, 255, 255}}
	for {
		select {
		case <-stopCh:
			return
		default:
		}
		_ = syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &syscall.Timeval{Sec: 1})
		n, _, err := syscall.Recvfrom(fd, buf, 0)
		if err != nil {
			if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EINTR) {
				continue
			}
			return
		}
		if !s.ShouldRespond(time.Now()) {
			continue
		}
		if reply, ok := s.HandleRequest(buf[:n]); ok {
			_ = syscall.Sendto(fd, reply, 0, bcast)
		}
	}
}

func ipToUint32(ip net.IP) uint32 {
	ip4 := ip.To4()
	if ip4 == nil {
		return 0
	}
	return binary.BigEndian.Uint32(ip4)
}

func uint32ToIP(v uint32) net.IP {
	return net.IPv4(byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
}
