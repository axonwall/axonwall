package engine

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"net"
	"syscall"
	"time"
	"unsafe"
)

// DHCPv4 constants (RFC 2131 & RFC 2132)
const (
	bootpRequest = 1
	bootpReply   = 2
	htypeEther   = 1

	dhcpMagicCookie = 0x63825363

	dhcpOptSubnetMask   = 1
	dhcpOptRouter       = 3
	dhcpOptDNS          = 6
	dhcpOptRequestedIP  = 50
	dhcpOptLeaseTime    = 51
	dhcpOptMsgType      = 53
	dhcpOptServerID     = 54
	dhcpOptParamReqList = 55
	dhcpOptEnd          = 255

	dhcpMsgDiscover = 1
	dhcpMsgOffer    = 2
	dhcpMsgRequest  = 3
	dhcpMsgAck      = 5
	dhcpMsgNak      = 6
)

// DHCPv4Lease represents a leased IPv4 configuration obtained from a DHCP server.
type DHCPv4Lease struct {
	CIDR      string        // e.g. "203.0.113.42/24"
	IP        net.IP        // e.g. 203.0.113.42
	Netmask   net.IPMask    // e.g. ffffff00
	Gateway   string        // e.g. "203.0.113.1"
	DNS       []string      // Option 6 DNS server IPs
	ServerIP  net.IP        // DHCP server identifier
	LeaseTime time.Duration // e.g. 24h
}

// BuildDHCPv4Packet constructs a 300-byte RFC 2131 BOOTP/DHCPv4 packet.
func BuildDHCPv4Packet(msgType byte, xid uint32, mac net.HardwareAddr, requestedIP, serverID net.IP) []byte {
	pkt := make([]byte, 300)
	pkt[0] = bootpRequest
	pkt[1] = htypeEther
	pkt[2] = 6 // Ethernet MAC length
	pkt[3] = 0 // hops
	binary.BigEndian.PutUint32(pkt[4:8], xid)
	// Broadcast flag (0x8000) so server replies via broadcast before interface has an IP
	binary.BigEndian.PutUint16(pkt[10:12], 0x8000)
	copy(pkt[28:34], mac)

	// Magic cookie at offset 236
	binary.BigEndian.PutUint32(pkt[236:240], dhcpMagicCookie)

	opt := 240
	// Option 53: DHCP Message Type
	pkt[opt] = dhcpOptMsgType
	pkt[opt+1] = 1
	pkt[opt+2] = msgType
	opt += 3

	if msgType == dhcpMsgRequest {
		if ip4 := requestedIP.To4(); ip4 != nil {
			pkt[opt] = dhcpOptRequestedIP
			pkt[opt+1] = 4
			copy(pkt[opt+2:opt+6], ip4)
			opt += 6
		}
		if srv4 := serverID.To4(); srv4 != nil {
			pkt[opt] = dhcpOptServerID
			pkt[opt+1] = 4
			copy(pkt[opt+2:opt+6], srv4)
			opt += 6
		}
	}

	// Option 55: Parameter Request List (Subnet Mask, Router, DNS)
	pkt[opt] = dhcpOptParamReqList
	pkt[opt+1] = 3
	pkt[opt+2] = dhcpOptSubnetMask
	pkt[opt+3] = dhcpOptRouter
	pkt[opt+4] = dhcpOptDNS
	opt += 5

	// Option 255: End
	pkt[opt] = dhcpOptEnd
	return pkt
}

// ParseDHCPv4Packet parses a BOOTP/DHCPv4 reply packet matching xid.
func ParseDHCPv4Packet(pkt []byte, expectedXID uint32) (msgType byte, lease DHCPv4Lease, err error) {
	if len(pkt) < 240 {
		return 0, lease, fmt.Errorf("packet too short (%d bytes)", len(pkt))
	}
	if pkt[0] != bootpReply {
		return 0, lease, fmt.Errorf("not a BOOTP reply (op=%d)", pkt[0])
	}
	xid := binary.BigEndian.Uint32(pkt[4:8])
	if xid != expectedXID {
		return 0, lease, fmt.Errorf("xid mismatch: got 0x%x, want 0x%x", xid, expectedXID)
	}
	cookie := binary.BigEndian.Uint32(pkt[236:240])
	if cookie != dhcpMagicCookie {
		return 0, lease, fmt.Errorf("invalid DHCP magic cookie 0x%x", cookie)
	}

	yiaddr := net.IPv4(pkt[16], pkt[17], pkt[18], pkt[19])
	lease.IP = yiaddr
	lease.Netmask = net.CIDRMask(24, 32) // default /24 if server omits Option 1
	lease.LeaseTime = 3600 * time.Second

	pos := 240
	for pos < len(pkt) {
		code := pkt[pos]
		if code == dhcpOptEnd {
			break
		}
		if code == 0 { // Pad
			pos++
			continue
		}
		if pos+1 >= len(pkt) {
			break
		}
		l := int(pkt[pos+1])
		if pos+2+l > len(pkt) {
			break
		}
		val := pkt[pos+2 : pos+2+l]
		switch code {
		case dhcpOptMsgType:
			if l >= 1 {
				msgType = val[0]
			}
		case dhcpOptSubnetMask:
			if l == 4 {
				lease.Netmask = net.IPv4Mask(val[0], val[1], val[2], val[3])
			}
		case dhcpOptRouter:
			if l >= 4 {
				lease.Gateway = net.IPv4(val[0], val[1], val[2], val[3]).String()
			}
		case dhcpOptDNS:
			for off := 0; off+4 <= l; off += 4 {
				lease.DNS = append(lease.DNS, net.IPv4(val[off], val[off+1], val[off+2], val[off+3]).String())
			}
		case dhcpOptServerID:
			if l == 4 {
				lease.ServerIP = net.IPv4(val[0], val[1], val[2], val[3])
			}
		case dhcpOptLeaseTime:
			if l == 4 {
				secs := binary.BigEndian.Uint32(val)
				lease.LeaseTime = time.Duration(secs) * time.Second
			}
		}
		pos += 2 + l
	}

	if (msgType == dhcpMsgOffer || msgType == dhcpMsgAck) && (yiaddr == nil || yiaddr.IsUnspecified()) {
		return msgType, lease, fmt.Errorf("DHCP reply returned unspecified yiaddr 0.0.0.0")
	}

	ones, _ := lease.Netmask.Size()
	if ones == 0 {
		ones = 24
	}
	lease.CIDR = fmt.Sprintf("%s/%d", lease.IP.String(), ones)
	return msgType, lease, nil
}

// ValidateDHCPv4Lease checks a parsed DHCP offer/ack for sanity before it is
// trusted. Audit C7: a rogue DHCP server used to be able to supply any gateway
// and DNS with no validation at all. There is no DHCP authentication (RFC 3118)
// in this handshake, so validation is the defence: the offered address must be
// a usable unicast IP, a supplied gateway must lie in the offered subnet, DNS
// servers must be unicast IPs, and the lease time must be sane.
func ValidateDHCPv4Lease(lease DHCPv4Lease) error {
	if lease.IP == nil || lease.IP.IsUnspecified() || lease.IP.IsLoopback() || lease.IP.IsMulticast() {
		return fmt.Errorf("DHCP lease has invalid offered IP %q", lease.IP.String())
	}
	if lease.Netmask == nil {
		return fmt.Errorf("DHCP lease has no netmask")
	}
	ones, bits := lease.Netmask.Size()
	if bits != 32 || ones == 0 || ones > 32 {
		return fmt.Errorf("DHCP lease has invalid netmask %q", lease.Netmask.String())
	}
	if lease.Gateway != "" {
		gw := net.ParseIP(lease.Gateway)
		if gw == nil {
			return fmt.Errorf("DHCP lease has invalid gateway %q", lease.Gateway)
		}
		gw4 := gw.To4()
		if gw4 == nil || gw4.IsUnspecified() || gw4.IsLoopback() || gw4.IsMulticast() || gw4.Equal(net.IPv4bcast) {
			return fmt.Errorf("DHCP lease has invalid gateway %q", lease.Gateway)
		}
		if ones == 32 {
			if gw4.Equal(lease.IP) {
				return fmt.Errorf("DHCP /32 gateway %q cannot equal offered IP %q", lease.Gateway, lease.IP)
			}
		} else {
			// Gateway must be on-link in the offered subnet.
			_, subnet, err := net.ParseCIDR(lease.CIDR)
			if err != nil || !subnet.Contains(gw) {
				return fmt.Errorf("DHCP gateway %q is not in offered subnet %q", lease.Gateway, lease.CIDR)
			}
		}
	}
	for _, dns := range lease.DNS {
		ip := net.ParseIP(dns)
		if ip == nil || ip.IsUnspecified() || ip.IsLoopback() || ip.IsMulticast() {
			return fmt.Errorf("DHCP lease has invalid DNS server %q", dns)
		}
	}
	if lease.ServerIP != nil && (lease.ServerIP.IsUnspecified() || lease.ServerIP.IsLoopback() || lease.ServerIP.IsMulticast()) {
		return fmt.Errorf("DHCP lease has invalid server identifier %q", lease.ServerIP.String())
	}
	if lease.LeaseTime <= 0 || lease.LeaseTime > 30*24*time.Hour {
		return fmt.Errorf("DHCP lease time %s is out of range", lease.LeaseTime)
	}
	return nil
}

// validateDHCPSender checks the UDP source of a DHCP reply. Audit C7: the old
// code discarded the sender entirely and accepted the first reply matching
// xid/chaddr. The sender must be a unicast IPv4 address, and when a server is
// pinned it must be that server. (Relays are not distinguished here: a pinned
// server rejects relayed replies, which is the intended fail-closed behaviour
// for a pinned interface; unpinned interfaces still accept relayed replies,
// whose ServerID option is then checked by ValidateDHCPv4Lease.)
func validateDHCPSender(from syscall.Sockaddr, expectedServer net.IP) error {
	sa, ok := from.(*syscall.SockaddrInet4)
	if !ok {
		return fmt.Errorf("DHCP reply from non-IPv4 source")
	}
	sender := net.IPv4(sa.Addr[0], sa.Addr[1], sa.Addr[2], sa.Addr[3])
	if sender.IsUnspecified() || sender.IsLoopback() || sender.IsMulticast() {
		return fmt.Errorf("DHCP reply from invalid source %s", sender)
	}
	if expectedServer != nil && !sender.Equal(expectedServer) {
		return fmt.Errorf("DHCP reply from unexpected server %s (expected %s)", sender, expectedServer)
	}
	return nil
}

// AcquireDHCPv4Lease performs a pure-Go RFC 2131 DORA handshake on `dev` without external binaries.
func AcquireDHCPv4Lease(dev string, timeout time.Duration) (DHCPv4Lease, error) {
	return AcquireDHCPv4LeaseWithServer(dev, timeout, nil)
}

func inetChecksum(parts ...[]byte) uint16 {
	var sum uint32
	var odd bool
	var carryByte byte
	for _, b := range parts {
		i := 0
		if odd && len(b) > 0 {
			sum += uint32(carryByte)<<8 | uint32(b[0])
			odd = false
			i = 1
		}
		for ; i+1 < len(b); i += 2 {
			sum += uint32(b[i])<<8 | uint32(b[i+1])
		}
		if i < len(b) {
			odd = true
			carryByte = b[i]
		}
	}
	if odd {
		sum += uint32(carryByte) << 8
	}
	for sum>>16 != 0 {
		sum = (sum >> 16) + (sum & 0xffff)
	}
	return ^uint16(sum)
}

func htonsU16(v uint16) uint16 {
	var b [2]byte
	binary.BigEndian.PutUint16(b[:], v)
	return *(*uint16)(unsafe.Pointer(&b[0]))
}

func buildIPv4UDPPacket(srcIP, dstIP [4]byte, srcPort, dstPort uint16, payload []byte) []byte {
	udpLen := 8 + len(payload)
	totalLen := 20 + udpLen
	pkt := make([]byte, totalLen)

	pkt[0] = 0x45 // IPv4, IHL=5 (20 bytes)
	pkt[1] = 0x00
	binary.BigEndian.PutUint16(pkt[2:4], uint16(totalLen))
	binary.BigEndian.PutUint16(pkt[4:6], 0)
	binary.BigEndian.PutUint16(pkt[6:8], 0x4000) // DF
	pkt[8] = 64                                  // TTL
	pkt[9] = 17                                  // UDP
	copy(pkt[12:16], srcIP[:])
	copy(pkt[16:20], dstIP[:])
	binary.BigEndian.PutUint16(pkt[10:12], inetChecksum(pkt[0:20]))

	binary.BigEndian.PutUint16(pkt[20:22], srcPort)
	binary.BigEndian.PutUint16(pkt[22:24], dstPort)
	binary.BigEndian.PutUint16(pkt[24:26], uint16(udpLen))
	copy(pkt[28:], payload)

	var pseudo [12]byte
	copy(pseudo[0:4], srcIP[:])
	copy(pseudo[4:8], dstIP[:])
	pseudo[8] = 0
	pseudo[9] = 17
	binary.BigEndian.PutUint16(pseudo[10:12], uint16(udpLen))
	csum := inetChecksum(pseudo[:], pkt[20:])
	if csum == 0 {
		csum = 0xffff
	}
	binary.BigEndian.PutUint16(pkt[26:28], csum)
	return pkt
}

func parseDHCPv4FromIPv4Frame(frame []byte) ([]byte, *syscall.SockaddrInet4, bool) {
	if len(frame) < 28 {
		return nil, nil, false
	}
	if frame[0]>>4 != 4 {
		return nil, nil, false
	}
	ihl := int(frame[0]&0x0f) * 4
	if ihl < 20 || len(frame) < ihl+8 {
		return nil, nil, false
	}
	if frame[9] != 17 {
		return nil, nil, false
	}
	totalLen := int(binary.BigEndian.Uint16(frame[2:4]))
	if totalLen > len(frame) || totalLen < ihl+8 {
		return nil, nil, false
	}
	// Ignore fragmented UDP packets
	if binary.BigEndian.Uint16(frame[6:8])&0x1fff != 0 {
		return nil, nil, false
	}
	srcPort := binary.BigEndian.Uint16(frame[ihl : ihl+2])
	dstPort := binary.BigEndian.Uint16(frame[ihl+2 : ihl+4])
	udpLen := int(binary.BigEndian.Uint16(frame[ihl+4 : ihl+6]))
	if srcPort != 67 || dstPort != 68 || udpLen < 8 || ihl+udpLen > totalLen {
		return nil, nil, false
	}
	var from syscall.SockaddrInet4
	from.Port = int(srcPort)
	copy(from.Addr[:], frame[12:16])
	return frame[ihl+8 : ihl+udpLen], &from, true
}

// AcquireDHCPv4LeaseWithServer is AcquireDHCPv4Lease with an optional pinned
// DHCP server (Audit C7). When expectedServer is non-nil, offers and acks from
// any other server are rejected.
func AcquireDHCPv4LeaseWithServer(dev string, timeout time.Duration, expectedServer net.IP) (DHCPv4Lease, error) {
	var lease DHCPv4Lease
	iface, err := net.InterfaceByName(dev)
	if err != nil {
		return lease, fmt.Errorf("interface %s not found: %w", dev, err)
	}
	if len(iface.HardwareAddr) < 6 {
		return lease, fmt.Errorf("interface %s has no 6-byte Ethernet MAC", dev)
	}

	var xidBytes [4]byte
	_, _ = rand.Read(xidBytes[:])
	xid := binary.BigEndian.Uint32(xidBytes[:])

	ethProto := htonsU16(syscall.ETH_P_IP)
	fd, err := syscall.Socket(syscall.AF_PACKET, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC, int(ethProto))
	if err != nil {
		return lease, fmt.Errorf("DHCPv4 AF_PACKET socket on %s failed: %w", dev, err)
	}
	defer syscall.Close(fd)

	if timeout <= 0 {
		timeout = 3 * time.Second
	}

	bindAddr := &syscall.SockaddrLinklayer{
		Protocol: ethProto,
		Ifindex:  iface.Index,
	}
	if err := syscall.Bind(fd, bindAddr); err != nil {
		return lease, fmt.Errorf("DHCPv4 AF_PACKET bind on %s failed: %w", dev, err)
	}

	bcastLL := &syscall.SockaddrLinklayer{
		Protocol: ethProto,
		Ifindex:  iface.Index,
		Halen:    6,
		Addr:     [8]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
	}

	const maxAttempts = 3
	perAttempt := timeout / maxAttempts
	if perAttempt < 500*time.Millisecond {
		perAttempt = 500 * time.Millisecond
	}

	// 1-2. Send DHCPDISCOVER with exponential backoff and wait for DHCPOFFER
	buf := make([]byte, 2048)
	var offer DHCPv4Lease
	discover := buildIPv4UDPPacket([4]byte{0, 0, 0, 0}, [4]byte{255, 255, 255, 255}, 68, 67, BuildDHCPv4Packet(dhcpMsgDiscover, xid, iface.HardwareAddr, nil, nil))
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := syscall.Sendto(fd, discover, 0, bcastLL); err != nil {
			return lease, fmt.Errorf("DHCPDISCOVER send failed: %w", err)
		}
		waitDur := perAttempt << attempt
		if waitDur > timeout {
			waitDur = timeout
		}
		deadline := time.Now().Add(waitDur)
		for time.Now().Before(deadline) {
			rem := time.Until(deadline)
			if rem < time.Microsecond {
				break
			}
			remTv := syscall.NsecToTimeval(rem.Nanoseconds())
			_ = syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &remTv)
			n, _, recvErr := syscall.Recvfrom(fd, buf, 0)
			if recvErr != nil {
				if recvErr == syscall.EINTR {
					continue
				}
				break
			}
			dhcpPayload, from, ok := parseDHCPv4FromIPv4Frame(buf[:n])
			if !ok {
				continue
			}
			if len(dhcpPayload) >= 34 && !bytes.Equal(dhcpPayload[28:34], iface.HardwareAddr[:6]) {
				continue
			}
			mType, parsed, pErr := ParseDHCPv4Packet(bytes.Clone(dhcpPayload), xid)
			// Audit C7: validate the sender and the offer before trusting it.
			if pErr == nil && mType == dhcpMsgOffer && parsed.IP != nil && !parsed.IP.IsUnspecified() {
				if err := validateDHCPSender(from, expectedServer); err != nil {
					continue
				}
				if expectedServer != nil && parsed.ServerIP != nil && !parsed.ServerIP.Equal(expectedServer) {
					continue
				}
				if err := ValidateDHCPv4Lease(parsed); err != nil {
					continue
				}
				offer = parsed
				break
			}
		}
		if offer.IP != nil && !offer.IP.IsUnspecified() {
			break
		}
	}
	if offer.IP == nil || offer.IP.IsUnspecified() {
		return lease, fmt.Errorf("timed out waiting for valid DHCPOFFER on %s", dev)
	}

	// 3-4. Send DHCPREQUEST with retry backoff and wait for DHCPACK
	request := buildIPv4UDPPacket([4]byte{0, 0, 0, 0}, [4]byte{255, 255, 255, 255}, 68, 67, BuildDHCPv4Packet(dhcpMsgRequest, xid, iface.HardwareAddr, offer.IP, offer.ServerIP))
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := syscall.Sendto(fd, request, 0, bcastLL); err != nil {
			return lease, fmt.Errorf("DHCPREQUEST send failed: %w", err)
		}
		waitDur := perAttempt << attempt
		if waitDur > timeout {
			waitDur = timeout
		}
		ackDeadline := time.Now().Add(waitDur)
		for time.Now().Before(ackDeadline) {
			rem := time.Until(ackDeadline)
			if rem < time.Microsecond {
				break
			}
			remTv := syscall.NsecToTimeval(rem.Nanoseconds())
			_ = syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &remTv)
			n, _, recvErr := syscall.Recvfrom(fd, buf, 0)
			if recvErr != nil {
				if recvErr == syscall.EINTR {
					continue
				}
				break
			}
			dhcpPayload, from, ok := parseDHCPv4FromIPv4Frame(buf[:n])
			if !ok {
				continue
			}
			if len(dhcpPayload) >= 34 && !bytes.Equal(dhcpPayload[28:34], iface.HardwareAddr[:6]) {
				continue
			}
			mType, parsed, pErr := ParseDHCPv4Packet(bytes.Clone(dhcpPayload), xid)
			if pErr == nil {
				// Audit C7: validate sender, pinned server and lease before
				// accepting the ACK.
				if err := validateDHCPSender(from, expectedServer); err != nil {
					continue
				}
				if expectedServer != nil && parsed.ServerIP != nil && !parsed.ServerIP.Equal(expectedServer) {
					continue
				}
				if mType == dhcpMsgAck && parsed.IP != nil && !parsed.IP.IsUnspecified() {
					if err := ValidateDHCPv4Lease(parsed); err != nil {
						continue
					}
					return parsed, nil
				}
				if mType == dhcpMsgNak {
					return lease, fmt.Errorf("received DHCPNAK from server on %s", dev)
				}
			}
		}
	}

	return lease, fmt.Errorf("timed out waiting for DHCPACK on %s", dev)
}

// BuildDHCPv4RenewPacket constructs a 300-byte RFC 2131 DHCPREQUEST packet for
// RENEWING/REBINDING with ciaddr populated and without Options 50 or 54.
func BuildDHCPv4RenewPacket(xid uint32, mac net.HardwareAddr, clientIP net.IP, broadcast bool) []byte {
	pkt := make([]byte, 300)
	pkt[0] = bootpRequest
	pkt[1] = htypeEther
	pkt[2] = 6
	pkt[3] = 0
	binary.BigEndian.PutUint32(pkt[4:8], xid)
	if broadcast {
		binary.BigEndian.PutUint16(pkt[10:12], 0x8000)
	}
	if ip4 := clientIP.To4(); ip4 != nil {
		copy(pkt[12:16], ip4) // ciaddr
	}
	copy(pkt[28:34], mac)
	binary.BigEndian.PutUint32(pkt[236:240], dhcpMagicCookie)

	opt := 240
	pkt[opt] = dhcpOptMsgType
	pkt[opt+1] = 1
	pkt[opt+2] = dhcpMsgRequest
	opt += 3

	pkt[opt] = dhcpOptParamReqList
	pkt[opt+1] = 3
	pkt[opt+2] = dhcpOptSubnetMask
	pkt[opt+3] = dhcpOptRouter
	pkt[opt+4] = dhcpOptDNS
	opt += 5

	pkt[opt] = dhcpOptEnd
	return pkt
}

// RenewDHCPv4Lease attempts an RFC 2131 DHCPv4 lease renewal/rebind and falls back
// to a full validated DORA acquisition on timeout or DHCPNAK.
func RenewDHCPv4Lease(dev string, prev DHCPv4Lease, timeout time.Duration, expectedServer net.IP) (DHCPv4Lease, error) {
	ip4 := prev.IP.To4()
	if ip4 == nil || ip4.IsUnspecified() {
		return AcquireDHCPv4LeaseWithServer(dev, timeout, expectedServer)
	}
	iface, err := net.InterfaceByName(dev)
	if err != nil {
		return DHCPv4Lease{}, fmt.Errorf("interface %s not found: %w", dev, err)
	}
	if len(iface.HardwareAddr) < 6 {
		return DHCPv4Lease{}, fmt.Errorf("interface %s has no 6-byte Ethernet MAC", dev)
	}
	if timeout <= 0 {
		timeout = 6 * time.Second
	}

	var xidBytes [4]byte
	_, _ = rand.Read(xidBytes[:])
	xid := binary.BigEndian.Uint32(xidBytes[:])

	ethProto := htonsU16(syscall.ETH_P_IP)
	fd, err := syscall.Socket(syscall.AF_PACKET, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC, int(ethProto))
	if err != nil {
		return AcquireDHCPv4LeaseWithServer(dev, timeout, expectedServer)
	}
	defer syscall.Close(fd)

	bindAddr := &syscall.SockaddrLinklayer{
		Protocol: ethProto,
		Ifindex:  iface.Index,
	}
	if err := syscall.Bind(fd, bindAddr); err != nil {
		return AcquireDHCPv4LeaseWithServer(dev, timeout, expectedServer)
	}
	bcastLL := &syscall.SockaddrLinklayer{
		Protocol: ethProto,
		Ifindex:  iface.Index,
		Halen:    6,
		Addr:     [8]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
	}

	var srcArr [4]byte
	copy(srcArr[:], ip4)
	renewPkt := buildIPv4UDPPacket(srcArr, [4]byte{255, 255, 255, 255}, 68, 67, BuildDHCPv4RenewPacket(xid, iface.HardwareAddr, ip4, true))

	buf := make([]byte, 2048)
	const maxAttempts = 2
	perAttempt := timeout / maxAttempts
	if perAttempt < 500*time.Millisecond {
		perAttempt = 500 * time.Millisecond
	}

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := syscall.Sendto(fd, renewPkt, 0, bcastLL); err != nil {
			break
		}
		deadline := time.Now().Add(perAttempt)
		for time.Now().Before(deadline) {
			rem := time.Until(deadline)
			if rem < time.Microsecond {
				break
			}
			remTv := syscall.NsecToTimeval(rem.Nanoseconds())
			_ = syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &remTv)
			n, _, recvErr := syscall.Recvfrom(fd, buf, 0)
			if recvErr != nil {
				if recvErr == syscall.EINTR {
					continue
				}
				break
			}
			dhcpPayload, from, ok := parseDHCPv4FromIPv4Frame(buf[:n])
			if !ok {
				continue
			}
			if len(dhcpPayload) >= 34 && !bytes.Equal(dhcpPayload[28:34], iface.HardwareAddr[:6]) {
				continue
			}
			mType, parsed, pErr := ParseDHCPv4Packet(bytes.Clone(dhcpPayload), xid)
			if pErr != nil {
				continue
			}
			if err := validateDHCPSender(from, expectedServer); err != nil {
				continue
			}
			if expectedServer != nil && parsed.ServerIP != nil && !parsed.ServerIP.Equal(expectedServer) {
				continue
			}
			if mType == dhcpMsgAck && parsed.IP != nil && !parsed.IP.IsUnspecified() {
				if err := ValidateDHCPv4Lease(parsed); err != nil {
					continue
				}
				return parsed, nil
			}
			if mType == dhcpMsgNak {
				return AcquireDHCPv4LeaseWithServer(dev, timeout, expectedServer)
			}
		}
	}

	return AcquireDHCPv4LeaseWithServer(dev, timeout, expectedServer)
}

// SendGratuitousARP broadcasts pure-Go ARP Request and Reply packets on dev so peers
// and L2 bridges immediately update their ARP cache for ip.
func SendGratuitousARP(dev string, ip net.IP) error {
	ip4 := ip.To4()
	if ip4 == nil || ip4.IsUnspecified() {
		return nil
	}
	iface, err := net.InterfaceByName(dev)
	if err != nil {
		return err
	}
	if len(iface.HardwareAddr) < 6 {
		return fmt.Errorf("interface %s has no 6-byte Ethernet MAC", dev)
	}

	ethProto := htonsU16(syscall.ETH_P_ARP)
	fd, err := syscall.Socket(syscall.AF_PACKET, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC, int(ethProto))
	if err != nil {
		return err
	}
	defer syscall.Close(fd)

	bcastLL := &syscall.SockaddrLinklayer{
		Protocol: ethProto,
		Ifindex:  iface.Index,
		Halen:    6,
		Addr:     [8]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
	}

	buildARP := func(op uint16, tha []byte) []byte {
		pkt := make([]byte, 28)
		binary.BigEndian.PutUint16(pkt[0:2], 1)      // Ethernet
		binary.BigEndian.PutUint16(pkt[2:4], 0x0800) // IPv4
		pkt[4] = 6                                   // hlen
		pkt[5] = 4                                   // plen
		binary.BigEndian.PutUint16(pkt[6:8], op)
		copy(pkt[8:14], iface.HardwareAddr[:6]) // sha
		copy(pkt[14:18], ip4)                   // spa
		if len(tha) >= 6 {
			copy(pkt[18:24], tha[:6])
		}
		copy(pkt[24:28], ip4) // tpa
		return pkt
	}

	_ = syscall.Sendto(fd, buildARP(1, nil), 0, bcastLL)
	_ = syscall.Sendto(fd, buildARP(2, iface.HardwareAddr[:6]), 0, bcastLL)
	return nil
}
