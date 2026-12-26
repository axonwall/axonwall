package engine

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

var nlSeq atomic.Uint32

// EdgeNetworkEngine configures network interfaces, IP addresses, and kernel routes
// directly via Linux Netlink sockets (NETLINK_ROUTE) and sysfs/ioctl without requiring
// external userland binaries (/sbin/ip or /sbin/ifconfig).
type EdgeNetworkEngine struct {
	SysClassNetDir   string
	dhcpMu           sync.Mutex
	dhcpRenewCancels map[string]context.CancelFunc
	factoryMACs      map[string]string
}

func NewEdgeNetworkEngine() *EdgeNetworkEngine {
	return &EdgeNetworkEngine{
		SysClassNetDir:   "/sys/class/net",
		dhcpRenewCancels: make(map[string]context.CancelFunc),
		factoryMACs:      make(map[string]string),
	}
}

func (e *EdgeNetworkEngine) cancelDHCPv4Renewal(dev string) {
	e.dhcpMu.Lock()
	defer e.dhcpMu.Unlock()
	if e.dhcpRenewCancels == nil {
		return
	}
	if cancel, ok := e.dhcpRenewCancels[dev]; ok {
		cancel()
		delete(e.dhcpRenewCancels, dev)
	}
}

func (e *EdgeNetworkEngine) hasDHCPv4Renewal(dev string) bool {
	e.dhcpMu.Lock()
	defer e.dhcpMu.Unlock()
	_, ok := e.dhcpRenewCancels[dev]
	return ok
}

func currentInterfaceGlobalIPv4(dev string) (cidr string, ip net.IP) {
	iface, err := net.InterfaceByName(dev)
	if err != nil {
		return "", nil
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return "", nil
	}
	for _, a := range addrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok || ipNet.IP == nil {
			continue
		}
		ip4 := ipNet.IP.To4()
		if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() || ip4.IsUnspecified() {
			continue
		}
		ones, _ := ipNet.Mask.Size()
		if ones == 0 {
			ones = 24
		}
		return fmt.Sprintf("%s/%d", ip4.String(), ones), ip4
	}
	return "", nil
}

func (e *EdgeNetworkEngine) startDHCPv4Renewal(dev string, initial DHCPv4Lease, expectedServer net.IP, explicitGw string) {
	if e.SysClassNetDir != "/sys/class/net" {
		return
	}
	e.dhcpMu.Lock()
	if e.dhcpRenewCancels == nil {
		e.dhcpRenewCancels = make(map[string]context.CancelFunc)
	}
	if prev, ok := e.dhcpRenewCancels[dev]; ok {
		prev()
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.dhcpRenewCancels[dev] = cancel
	e.dhcpMu.Unlock()

	go func() {
		current := initial
		for {
			waitDur := current.LeaseTime / 2
			if waitDur < 60*time.Second {
				waitDur = 60 * time.Second
			}
			if waitDur > 12*time.Hour {
				waitDur = 12 * time.Hour
			}

			timer := time.NewTimer(waitDur)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}

			renewed, err := RenewDHCPv4Lease(dev, current, 6*time.Second, expectedServer)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				slog.Warn("DHCPv4 lease renewal failed; keeping current address and retrying", "device", dev, "error", err)
				retryTimer := time.NewTimer(60 * time.Second)
				select {
				case <-ctx.Done():
					retryTimer.Stop()
					return
				case <-retryTimer.C:
				}
				continue
			}

			if renewed.CIDR != "" {
				if err := addInterfaceAddressNetlink(dev, renewed.CIDR); err != nil {
					slog.Warn("DHCPv4 renewal failed to apply address", "device", dev, "cidr", renewed.CIDR, "error", err)
				} else if current.CIDR != "" && current.CIDR != renewed.CIDR {
					_ = delInterfaceAddressNetlink(dev, current.CIDR)
				}
			}
			gw := strings.TrimSpace(explicitGw)
			if gw == "" {
				gw = strings.TrimSpace(renewed.Gateway)
			}
			if gw != "" {
				if err := e.AddRoute(EdgeRouteSpec{Destination: "default", Gateway: gw, Device: dev}); err != nil {
					slog.Warn("DHCPv4 renewal failed to refresh default route", "device", dev, "gateway", gw, "error", err)
				}
			}
			if renewed.IP != nil {
				_ = SendGratuitousARP(dev, renewed.IP)
			}
			slog.Info("Renewed edge WAN DHCPv4 lease", "device", dev, "cidr", renewed.CIDR, "gateway", gw, "leaseTime", renewed.LeaseTime.String())
			current = renewed
		}
	}()
}

// ValidateInterfaceSpec checks that an EdgeInterfaceSpec is free of injection or malformed values.
func ValidateInterfaceSpec(spec EdgeInterfaceSpec) error {
	dev := strings.TrimSpace(spec.Device)
	if dev == "" || !validRadioRegex.MatchString(dev) || strings.HasPrefix(dev, "-") || strings.Contains(dev, "..") {
		return fmt.Errorf("invalid interface device name: %q", spec.Device)
	}
	if spec.MTU != 0 && (spec.MTU < 576 || spec.MTU > 9216) {
		return fmt.Errorf("invalid MTU %d for %s (must be 576..9216)", spec.MTU, dev)
	}
	addr := strings.TrimSpace(spec.Address)
	if addr != "" && !strings.EqualFold(addr, "dhcp") {
		if _, _, err := net.ParseCIDR(addr); err != nil {
			return fmt.Errorf("invalid CIDR address %q for %s: %w", addr, dev, err)
		}
	}
	gw := strings.TrimSpace(spec.Gateway)
	if gw != "" {
		if net.ParseIP(gw) == nil {
			return fmt.Errorf("invalid gateway IP %q for %s", gw, dev)
		}
	}
	// Audit C7: a pinned DHCP server must be a valid IP.
	if srv := strings.TrimSpace(spec.ExpectedDHCPServer); srv != "" && net.ParseIP(srv) == nil {
		return fmt.Errorf("invalid expected DHCP server IP %q for %s", srv, dev)
	}
	if mac := strings.TrimSpace(spec.MAC); mac != "" {
		hw, err := net.ParseMAC(mac)
		if err != nil || len(hw) != 6 || hw[0]&1 == 1 {
			return fmt.Errorf("invalid unicast MAC %q for %s", mac, dev)
		}
	}
	for _, sec := range spec.SecondaryAddresses {
		if _, _, err := net.ParseCIDR(strings.TrimSpace(sec)); err != nil {
			return fmt.Errorf("invalid secondary CIDR %q for %s: %w", sec, dev, err)
		}
	}
	return nil
}

// ValidateRouteSpec checks that an EdgeRouteSpec has a valid destination CIDR (or "default") and gateway IP.
func ValidateRouteSpec(route EdgeRouteSpec) error {
	dst := strings.TrimSpace(route.Destination)
	if dst == "" {
		return fmt.Errorf("route destination cannot be empty")
	}
	gw := strings.TrimSpace(route.Gateway)
	gwIP := net.ParseIP(gw)
	if gw == "" || gwIP == nil {
		return fmt.Errorf("invalid route gateway IP %q", route.Gateway)
	}
	if !strings.EqualFold(dst, "default") {
		_, ipNet, err := net.ParseCIDR(dst)
		if err != nil {
			return fmt.Errorf("invalid route destination CIDR %q: %w", dst, err)
		}
		if (ipNet.IP.To4() != nil) != (gwIP.To4() != nil) {
			return fmt.Errorf("route address family mismatch between destination %q and gateway %q", dst, gw)
		}
	}
	dev := strings.TrimSpace(route.Device)
	if dev != "" && (!validRadioRegex.MatchString(dev) || strings.HasPrefix(dev, "-") || strings.Contains(dev, "..")) {
		return fmt.Errorf("invalid route device %q", route.Device)
	}
	return nil
}

// BringUpLoopback configures the kernel loopback interface (lo -> 127.0.0.1/8 UP) via native Netlink/ioctl.
func (e *EdgeNetworkEngine) BringUpLoopback() error {
	loSpec := EdgeInterfaceSpec{
		Name:    "loopback",
		Device:  "lo",
		Address: "127.0.0.1/8",
		Enabled: true,
	}
	return e.ConfigureInterface(loSpec)
}

// SetLinkUp toggles an interface's administrative IFF_UP flag via ioctl SIOCSIFFLAGS.
func (e *EdgeNetworkEngine) SetLinkUp(dev string, up bool) error {
	dev = strings.TrimSpace(dev)
	if dev == "" || !validRadioRegex.MatchString(dev) {
		return fmt.Errorf("invalid interface name %q", dev)
	}
	return setInterfaceFlags(dev, up)
}

// SetLinkMAC sets an Ethernet interface hardware MAC address via ioctl SIOCSIFHWADDR.
func (e *EdgeNetworkEngine) SetLinkMAC(dev, mac string) error {
	dev = strings.TrimSpace(dev)
	if dev == "" || !validRadioRegex.MatchString(dev) || len(dev) >= syscall.IFNAMSIZ {
		return fmt.Errorf("invalid interface name %q", dev)
	}
	hw, err := net.ParseMAC(strings.TrimSpace(mac))
	if err != nil || len(hw) != 6 {
		return fmt.Errorf("invalid MAC address %q: %v", mac, err)
	}
	return setInterfaceMAC(dev, hw)
}

// RemoveAddress deletes an assigned CIDR address from an interface via Netlink RTM_DELADDR.
// A-M41 (round 2): removing an address that is already absent is success,
// not an error — the desired state (address not present) already holds.
// The kernel answers RTM_DELADDR for a missing address with
// EADDRNOTAVAIL/ENOENT, and Demote used to fail (and wedge on every
// retry) on exactly that routine case.
func (e *EdgeNetworkEngine) RemoveAddress(dev, cidr string) error {
	dev = strings.TrimSpace(dev)
	cidr = strings.TrimSpace(cidr)
	if dev == "" || !validRadioRegex.MatchString(dev) {
		return fmt.Errorf("invalid interface name %q", dev)
	}
	if _, _, err := net.ParseCIDR(cidr); err != nil {
		return fmt.Errorf("invalid CIDR %q: %w", cidr, err)
	}
	if err := delInterfaceAddressNetlink(dev, cidr); err != nil {
		if errors.Is(err, syscall.EADDRNOTAVAIL) || errors.Is(err, syscall.ENOENT) {
			return nil
		}
		return err
	}
	return nil
}

// ConfigureInterface applies link state, MTU, CIDR address, and optional default gateway to a network device.
func (e *EdgeNetworkEngine) ConfigureInterface(spec EdgeInterfaceSpec) error {
	if err := ValidateInterfaceSpec(spec); err != nil {
		return err
	}

	dev := strings.TrimSpace(spec.Device)

	// 0. Create 802.1Q VLAN subinterface (<parent>.<vlanId>) if absent before setting MTU/addresses
	if err := e.ensureVlanSubinterface(dev); err != nil {
		return err
	}

	// 1. Set MTU via /sys/class/net/<dev>/mtu if specified
	// A-L36: the old code discarded the write, so a hub-pushed MTU
	// the kernel refused was acked as configured.
	if spec.MTU > 0 {
		mtuPath := filepath.Join(e.SysClassNetDir, dev, "mtu")
		if err := os.WriteFile(mtuPath, []byte(strconv.Itoa(spec.MTU)+"\n"), 0644); err != nil {
			return fmt.Errorf("failed to set MTU %d on %s: %w", spec.MTU, dev, err)
		}
	}

	// 1b. Apply optional hardware MAC clone/override while link is briefly down.
	if targetMAC := strings.ToLower(strings.TrimSpace(spec.MAC)); targetMAC != "" {
		rawMAC, _ := os.ReadFile(filepath.Join(e.SysClassNetDir, dev, "address"))
		curMAC := strings.ToLower(strings.TrimSpace(string(rawMAC)))
		if curMAC != "" && curMAC != targetMAC {
			e.dhcpMu.Lock()
			if e.factoryMACs == nil {
				e.factoryMACs = make(map[string]string)
			}
			if _, ok := e.factoryMACs[dev]; !ok {
				e.factoryMACs[dev] = curMAC
			}
			e.dhcpMu.Unlock()
			_ = setInterfaceFlags(dev, false)
			if err := e.SetLinkMAC(dev, targetMAC); err != nil {
				return fmt.Errorf("failed to clone MAC %s onto %s: %w", targetMAC, dev, err)
			}
			slog.Info("Cloned Ethernet MAC onto interface", "device", dev, "mac", targetMAC, "factoryMac", curMAC)
		}
	}

	// 2. Set link UP or DOWN via ioctl SIOCSIFFLAGS
	if err := setInterfaceFlags(dev, spec.Enabled); err != nil {
		if !spec.Enabled {
			return fmt.Errorf("failed to set interface %s down: %w", dev, err)
		}
		slog.Debug("Native ioctl link state note", "device", dev, "enabled", spec.Enabled, "note", err)
	}

	if !spec.Enabled {
		e.cancelDHCPv4Renewal(dev)
		return nil
	}

	// 2b. Apply per-interface IPv6 mode (e.g. "disabled", "auto", "delegated", "static")
	// A-L36: the old code discarded the error, so a hub-pushed
	// IPv6Mode that failed to apply was acked as configured.
	if strings.TrimSpace(spec.IPv6Mode) != "" {
		if err := ApplyInterfaceIPv6Mode("/proc/sys", dev, spec.IPv6Mode); err != nil {
			return fmt.Errorf("failed to apply IPv6 mode %q on %s: %w", spec.IPv6Mode, dev, err)
		}
	}

	// 3. Assign CIDR address via native Netlink RTM_NEWADDR (or pure-Go DHCPv4 DORA handshake)
	rawAddr := strings.TrimSpace(spec.Address)
	addr := rawAddr
	gw := strings.TrimSpace(spec.Gateway)
	if !strings.EqualFold(addr, "dhcp") {
		e.cancelDHCPv4Renewal(dev)
	}
	if strings.EqualFold(addr, "dhcp") {
		var expectedServer net.IP
		if srv := strings.TrimSpace(spec.ExpectedDHCPServer); srv != "" {
			expectedServer = net.ParseIP(srv)
		}
		if !spec.ForceDHCP && spec.ExpectedDHCPServer == "" && HasActiveIPv4AndDefaultRoute(dev, "/proc/net/route") {
			if !e.hasDHCPv4Renewal(dev) {
				curCIDR, curIP := currentInterfaceGlobalIPv4(dev)
				if curIP != nil {
					e.startDHCPv4Renewal(dev, DHCPv4Lease{CIDR: curCIDR, IP: curIP, LeaseTime: 30 * time.Minute}, expectedServer, gw)
				}
			}
			slog.Debug("Preserving active WAN DHCPv4 lease and default route during interface sync", "device", dev)
			return nil
		}
		// Audit C7: the lease is validated (offer/ack sender, gateway in
		// the offered subnet, sane lease time) and, when a DHCP server is
		// pinned on the interface spec, only that server is accepted.
		// A DHCP-supplied gateway is used only when no gateway was
		// explicitly configured — DHCP must never override explicit config.
		lease, dhcpErr := AcquireDHCPv4LeaseWithServer(dev, 4*time.Second, expectedServer)
		if dhcpErr != nil {
			return fmt.Errorf("DHCPv4 lease acquisition failed on %s: %w", dev, dhcpErr)
		}
		if err := ValidateDHCPv4Lease(lease); err != nil {
			return fmt.Errorf("DHCPv4 lease on %s failed validation: %w", dev, err)
		}
		e.startDHCPv4Renewal(dev, lease, expectedServer, gw)
		addr = lease.CIDR
		if gw == "" && lease.Gateway != "" {
			gw = lease.Gateway
		}
	}

	if addr != "" {
		if err := addInterfaceAddressNetlink(dev, addr); err != nil {
			// Fallback to /sbin/ip if available. A-L2: if the
			// fallback fails too, that is an error — the old code
			// discarded the fallback's result, so an interface on
			// a nonexistent device was reported as configured.
			if ipBin, lookErr := exec.LookPath("ip"); lookErr == nil {
				if fbErr := exec.Command(ipBin, "addr", "replace", addr, "dev", dev).Run(); fbErr != nil {
					return fmt.Errorf("address assignment failed on %s (%s): netlink: %v; ip fallback: %w", dev, addr, err, fbErr)
				}
			} else {
				return fmt.Errorf("netlink address assignment failed on %s (%s): %w", dev, addr, err)
			}
		}
		if e.SysClassNetDir == "/sys/class/net" {
			if ip, _, pErr := net.ParseCIDR(addr); pErr == nil && ip != nil {
				if ip4 := ip.To4(); ip4 != nil {
					_ = SendGratuitousARP(dev, ip4)
					if !strings.EqualFold(rawAddr, "dhcp") {
						go func(d string, gip net.IP) {
							time.Sleep(3 * time.Second)
							_ = SendGratuitousARP(d, gip)
							time.Sleep(5 * time.Second)
							_ = SendGratuitousARP(d, gip)
						}(dev, append(net.IP(nil), ip4...))
					}
				}
			}
		}
	}

	// 3b. Assign secondary IPv4/IPv6 CIDR addresses on the same interface.
	for _, rawSec := range spec.SecondaryAddresses {
		sec := strings.TrimSpace(rawSec)
		if sec == "" {
			continue
		}
		if err := addInterfaceAddressNetlink(dev, sec); err != nil {
			if ipBin, lookErr := exec.LookPath("ip"); lookErr == nil {
				if fbErr := exec.Command(ipBin, "addr", "replace", sec, "dev", dev).Run(); fbErr != nil {
					return fmt.Errorf("secondary address assignment failed on %s (%s): %w", dev, sec, fbErr)
				}
			} else {
				return fmt.Errorf("netlink secondary address assignment failed on %s (%s): %w", dev, sec, err)
			}
		}
		if e.SysClassNetDir == "/sys/class/net" {
			if ip, _, pErr := net.ParseCIDR(sec); pErr == nil && ip.To4() != nil {
				_ = SendGratuitousARP(dev, ip.To4())
			}
		}
	}

	// 3c. Assign static/ULA IPv6 address if configured and IPv6 is not disabled on the interface
	// A-L36: the old code discarded the error while the IPv4 path
	// (round-1 A-L2) returns it, so a failing IPv6 address was
	// acked as configured. Mirror the IPv4 netlink + `ip`
	// fallback here so a working fallback still succeeds.
	v6Addr := strings.TrimSpace(spec.IPv6Address)
	if v6Addr != "" && !strings.EqualFold(strings.TrimSpace(spec.IPv6Mode), "disabled") {
		if err := addInterfaceAddressNetlink(dev, v6Addr); err != nil {
			if ipBin, lookErr := exec.LookPath("ip"); lookErr == nil {
				if fbErr := exec.Command(ipBin, "addr", "replace", v6Addr, "dev", dev).Run(); fbErr != nil {
					return fmt.Errorf("IPv6 address assignment failed on %s (%s): netlink: %v; ip fallback: %w", dev, v6Addr, err, fbErr)
				}
			} else {
				return fmt.Errorf("netlink IPv6 address assignment failed on %s (%s): %w", dev, v6Addr, err)
			}
		}
	}

	// 4. Configure default route if Gateway is specified
	if gw != "" {
		if _, ipNet, err := net.ParseCIDR(addr); err == nil {
			if ones, bits := ipNet.Mask.Size(); bits == 32 && ones == 32 {
				if gwIP := net.ParseIP(gw); gwIP != nil && gwIP.To4() != nil && !gwIP.Equal(ipNet.IP) {
					if err := e.addOnLinkHostRoute(dev, gwIP); err != nil {
						return err
					}
				}
			}
		}
		route := EdgeRouteSpec{
			Destination: "default",
			Gateway:     gw,
			Device:      dev,
		}
		if err := e.AddRoute(route); err != nil {
			return err
		}
	}

	slog.Info("Configured edge network interface", "name", spec.Name, "device", dev, "address", addr, "gateway", gw)
	return nil
}

// AddRoute installs or replaces a static or default route in the kernel via native Netlink RTM_NEWROUTE.
func (e *EdgeNetworkEngine) AddRoute(route EdgeRouteSpec) error {
	if err := ValidateRouteSpec(route); err != nil {
		return err
	}

	// A-L3: a non-empty route device that does not resolve used to
	// be silently dropped by addRouteNetlink, installing the route
	// with no device binding (so the kernel routed via an unintended
	// interface) while the caller reported the route installed as
	// specified. Fail here instead, matching ConfigureInterface's
	// existence check.
	if dev := strings.TrimSpace(route.Device); dev != "" {
		if _, err := net.InterfaceByName(dev); err != nil {
			return fmt.Errorf("route device %q does not exist: %w", route.Device, err)
		}
	}

	if err := addRouteNetlink(route); err != nil {
		if ipBin, lookErr := exec.LookPath("ip"); lookErr == nil {
			args := []string{"route", "replace", route.Destination, "via", route.Gateway}
			if route.Device != "" {
				args = append(args, "dev", route.Device)
			}
			if out, cmdErr := exec.Command(ipBin, args...).CombinedOutput(); cmdErr != nil {
				return fmt.Errorf("failed to add route %s via %s: %v (%s)", route.Destination, route.Gateway, cmdErr, string(out))
			}
			return nil
		}
		return fmt.Errorf("netlink route add failed (%s via %s): %w", route.Destination, route.Gateway, err)
	}

	slog.Info("Installed edge kernel route", "destination", route.Destination, "gateway", route.Gateway, "device", route.Device)
	return nil
}

// RemoveRoute deletes a static or default route from the kernel via native Netlink RTM_DELROUTE.
// A route that is already gone is a success (ESRCH / ENOENT) — the desired end state is "route absent".
// Unlike AddRoute it does not require the route device to exist: a deleted device takes its
// routes with it, so a missing device means the route is already gone.
func (e *EdgeNetworkEngine) RemoveRoute(route EdgeRouteSpec) error {
	if err := ValidateRouteSpec(route); err != nil {
		return err
	}

	if err := removeRouteNetlink(route); err != nil {
		if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ESRCH) {
			return nil
		}
		if ipBin, lookErr := exec.LookPath("ip"); lookErr == nil {
			args := []string{"route", "del", route.Destination, "via", route.Gateway}
			if route.Device != "" {
				args = append(args, "dev", route.Device)
			}
			if out, cmdErr := exec.Command(ipBin, args...).CombinedOutput(); cmdErr != nil {
				// `ip route del` exits non-zero when the route is
				// already gone ("RTNETLINK answers: No such
				// process") or its device is already gone
				// ("Cannot find device") — both are the desired
				// end state.
				if strings.Contains(string(out), "No such process") ||
					strings.Contains(string(out), "No such file or directory") ||
					strings.Contains(string(out), "Cannot find device") {
					return nil
				}
				return fmt.Errorf("failed to delete route %s via %s: %v (%s)", route.Destination, route.Gateway, cmdErr, string(out))
			}
			return nil
		}
		return fmt.Errorf("netlink route delete failed (%s via %s): %w", route.Destination, route.Gateway, err)
	}

	slog.Info("Removed edge kernel route", "destination", route.Destination, "gateway", route.Gateway, "device", route.Device)
	return nil
}

func removeRouteNetlink(route EdgeRouteSpec) error {
	msg, err := buildRouteDeleteNetlinkMessage(route)
	if err != nil {
		return err
	}
	return sendNetlinkRouteMessage(msg)
}

// ifreqFlags represents the C struct ifreq for SIOCGIFFLAGS / SIOCSIFFLAGS.
type ifreqFlags struct {
	Name  [syscall.IFNAMSIZ]byte
	Flags uint16
	Pad   [22]byte
}

func setInterfaceFlags(dev string, up bool) error {
	if len(dev) >= syscall.IFNAMSIZ {
		return fmt.Errorf("device name too long: %s", dev)
	}
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)

	var ifr ifreqFlags
	copy(ifr.Name[:], dev)

	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), uintptr(syscall.SIOCGIFFLAGS), uintptr(unsafe.Pointer(&ifr)))
	if errno != 0 {
		return errno
	}

	if up {
		ifr.Flags |= uint16(syscall.IFF_UP | syscall.IFF_RUNNING)
	} else {
		ifr.Flags &^= uint16(syscall.IFF_UP)
	}

	_, _, errno = syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), uintptr(syscall.SIOCSIFFLAGS), uintptr(unsafe.Pointer(&ifr)))
	if errno != 0 {
		return errno
	}
	return nil
}

type ifreqHwAddr struct {
	Name   [syscall.IFNAMSIZ]byte
	Family uint16
	Data   [14]byte
	Pad    [8]byte
}

func setInterfaceMAC(dev string, hw net.HardwareAddr) error {
	const (
		siocsifhwaddr = 0x8924
		arphrdEther   = 1
	)
	if len(dev) >= syscall.IFNAMSIZ {
		return fmt.Errorf("device name too long: %s", dev)
	}
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)

	var ifr ifreqHwAddr
	copy(ifr.Name[:], dev)
	ifr.Family = arphrdEther
	copy(ifr.Data[:], hw[:6])

	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), uintptr(siocsifhwaddr), uintptr(unsafe.Pointer(&ifr)))
	if errno == syscall.EBUSY {
		// SIOCSIFHWADDR returns EBUSY while IFF_UP is set; bounce link cleanly.
		if downErr := setInterfaceFlags(dev, false); downErr != nil {
			return downErr
		}
		_, _, errno = syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), uintptr(siocsifhwaddr), uintptr(unsafe.Pointer(&ifr)))
		if errno != 0 {
			_ = setInterfaceFlags(dev, true)
			return errno
		}
		return nil
	}
	if errno != 0 {
		return errno
	}
	return nil
}

func parseVlanDeviceName(dev string) (parent string, vlanID uint16, isVlan bool) {
	dot := strings.LastIndex(dev, ".")
	if dot <= 0 || dot >= len(dev)-1 {
		return "", 0, false
	}
	vid, err := strconv.Atoi(dev[dot+1:])
	if err != nil || vid < 1 || vid > 4094 {
		return "", 0, false
	}
	return dev[:dot], uint16(vid), true
}

func buildCreateVlanLinkNetlinkMessage(parentIndex int, vlanDev string, vlanID uint16) []byte {
	const (
		iflaIfname   = 3
		iflaLink     = 5
		iflaLinkInfo = 18
		iflaInfoKind = 1
		iflaInfoData = 2
		iflaVlanID   = 1
		nlaFNested   = 0x8000
	)
	// nlmsghdr (16B) + ifinfomsg (16B)
	msg := make([]byte, 32)
	msg = addRouteAttr(msg, iflaIfname, append([]byte(vlanDev), 0))
	var linkIdx [4]byte
	binary.NativeEndian.PutUint32(linkIdx[:], uint32(parentIndex))
	msg = addRouteAttr(msg, iflaLink, linkIdx[:])

	var vidBytes [2]byte
	binary.NativeEndian.PutUint16(vidBytes[:], vlanID)
	infoData := addRouteAttr(nil, iflaVlanID, vidBytes[:])
	linkInfo := addRouteAttr(nil, iflaInfoKind, []byte("vlan\x00"))
	linkInfo = addRouteAttr(linkInfo, iflaInfoData|nlaFNested, infoData)
	msg = addRouteAttr(msg, iflaLinkInfo|nlaFNested, linkInfo)

	binary.NativeEndian.PutUint32(msg[0:4], uint32(len(msg)))
	binary.NativeEndian.PutUint16(msg[4:6], uint16(syscall.RTM_NEWLINK))
	binary.NativeEndian.PutUint16(msg[6:8], uint16(syscall.NLM_F_REQUEST|syscall.NLM_F_CREATE|syscall.NLM_F_EXCL|syscall.NLM_F_ACK))
	binary.NativeEndian.PutUint32(msg[8:12], nlSeq.Add(1))
	binary.NativeEndian.PutUint32(msg[12:16], uint32(os.Getpid()))
	return msg
}

func (e *EdgeNetworkEngine) ensureVlanSubinterface(dev string) error {
	parent, vid, isVlan := parseVlanDeviceName(dev)
	if !isVlan {
		return nil
	}
	if _, err := net.InterfaceByName(dev); err == nil {
		return nil
	}
	if e.SysClassNetDir != "" {
		if _, err := os.Stat(filepath.Join(e.SysClassNetDir, dev)); err == nil {
			return nil
		}
	}
	parentIface, err := net.InterfaceByName(parent)
	if err != nil {
		return fmt.Errorf("VLAN parent interface %q does not exist for %s: %w", parent, dev, err)
	}
	_ = setInterfaceFlags(parent, true)
	nlMsg := buildCreateVlanLinkNetlinkMessage(parentIface.Index, dev, vid)
	if nlErr := sendNetlinkRouteMessage(nlMsg); nlErr != nil && !errors.Is(nlErr, syscall.EEXIST) {
		if ipBin, lookErr := exec.LookPath("ip"); lookErr == nil {
			if out, cmdErr := exec.Command(ipBin, "link", "add", "link", parent, "name", dev, "type", "vlan", "id", strconv.Itoa(int(vid))).CombinedOutput(); cmdErr != nil {
				if _, statErr := net.InterfaceByName(dev); statErr != nil {
					return fmt.Errorf("failed to create 802.1Q VLAN interface %s (parent %s, vlan %d): netlink: %v; ip fallback: %w (%s)",
						dev, parent, vid, nlErr, cmdErr, strings.TrimSpace(string(out)))
				}
			}
		} else {
			return fmt.Errorf("failed to create 802.1Q VLAN interface %s via netlink: %w", dev, nlErr)
		}
	}
	return nil
}

func addRouteAttr(buf []byte, attrType uint16, payload []byte) []byte {
	rtaLen := uint16(4 + len(payload))
	alignedLen := (int(rtaLen) + 3) & ^3
	attr := make([]byte, alignedLen)
	binary.NativeEndian.PutUint16(attr[0:2], rtaLen)
	binary.NativeEndian.PutUint16(attr[2:4], attrType)
	copy(attr[4:], payload)
	return append(buf, attr...)
}

func addInterfaceAddressNetlink(dev, cidr string) error {
	iface, err := net.InterfaceByName(dev)
	if err != nil {
		return err
	}
	ip, ipNet, err := net.ParseCIDR(cidr)
	if err != nil {
		return err
	}
	ones, _ := ipNet.Mask.Size()

	family := uint8(syscall.AF_INET)
	ipBytes := ip.To4()
	if ipBytes == nil {
		family = uint8(syscall.AF_INET6)
		ipBytes = ip.To16()
	}

	// Header (16 bytes) + ifaddrmsg (8 bytes)
	msg := make([]byte, 24)
	msg[16] = family
	msg[17] = uint8(ones)
	msg[18] = 0 // flags
	msg[19] = uint8(syscall.RT_SCOPE_UNIVERSE)
	binary.NativeEndian.PutUint32(msg[20:24], uint32(iface.Index))

	msg = addRouteAttr(msg, syscall.IFA_LOCAL, ipBytes)
	msg = addRouteAttr(msg, syscall.IFA_ADDRESS, ipBytes)

	binary.NativeEndian.PutUint32(msg[0:4], uint32(len(msg)))
	binary.NativeEndian.PutUint16(msg[4:6], uint16(syscall.RTM_NEWADDR))
	binary.NativeEndian.PutUint16(msg[6:8], uint16(syscall.NLM_F_REQUEST|syscall.NLM_F_CREATE|syscall.NLM_F_REPLACE|syscall.NLM_F_ACK))
	binary.NativeEndian.PutUint32(msg[8:12], nlSeq.Add(1))
	binary.NativeEndian.PutUint32(msg[12:16], uint32(os.Getpid()))

	return sendNetlinkRouteMessage(msg)
}

func delInterfaceAddressNetlink(dev, cidr string) error {
	iface, err := net.InterfaceByName(dev)
	if err != nil {
		return err
	}
	ip, ipNet, err := net.ParseCIDR(cidr)
	if err != nil {
		return err
	}
	ones, _ := ipNet.Mask.Size()

	family := uint8(syscall.AF_INET)
	ipBytes := ip.To4()
	if ipBytes == nil {
		family = uint8(syscall.AF_INET6)
		ipBytes = ip.To16()
	}

	msg := make([]byte, 24)
	msg[16] = family
	msg[17] = uint8(ones)
	msg[18] = 0
	msg[19] = uint8(syscall.RT_SCOPE_UNIVERSE)
	binary.NativeEndian.PutUint32(msg[20:24], uint32(iface.Index))

	msg = addRouteAttr(msg, syscall.IFA_LOCAL, ipBytes)
	msg = addRouteAttr(msg, syscall.IFA_ADDRESS, ipBytes)

	binary.NativeEndian.PutUint32(msg[0:4], uint32(len(msg)))
	binary.NativeEndian.PutUint16(msg[4:6], uint16(syscall.RTM_DELADDR))
	binary.NativeEndian.PutUint16(msg[6:8], uint16(syscall.NLM_F_REQUEST|syscall.NLM_F_ACK))
	binary.NativeEndian.PutUint32(msg[8:12], nlSeq.Add(1))
	binary.NativeEndian.PutUint32(msg[12:16], uint32(os.Getpid()))

	return sendNetlinkRouteMessage(msg)
}

func addRouteNetlink(route EdgeRouteSpec) error {
	msg, err := buildRouteNetlinkMessage(route)
	if err != nil {
		return err
	}
	return sendNetlinkRouteMessage(msg)
}

func (e *EdgeNetworkEngine) addOnLinkHostRoute(dev string, dstIP net.IP) error {
	msg, err := buildOnLinkHostRouteNetlinkMessage(dev, dstIP)
	if err != nil {
		return err
	}
	if err := sendNetlinkRouteMessage(msg); err != nil {
		if ipBin, lookErr := exec.LookPath("ip"); lookErr == nil {
			dst4 := dstIP.To4()
			if out, cmdErr := exec.Command(ipBin, "route", "replace", dst4.String()+"/32", "dev", strings.TrimSpace(dev), "scope", "link").CombinedOutput(); cmdErr != nil {
				return fmt.Errorf("failed to add on-link host route %s/32 dev %s: %v (%s)", dst4.String(), dev, cmdErr, string(out))
			}
			return nil
		}
		return fmt.Errorf("netlink on-link host route add failed (%s/32 dev %s): %w", dstIP.String(), dev, err)
	}
	slog.Info("Installed on-link /32 gateway host route", "gateway", dstIP.String(), "device", dev)
	return nil
}

func buildOnLinkHostRouteNetlinkMessage(dev string, dstIP net.IP) ([]byte, error) {
	dst4 := dstIP.To4()
	if dst4 == nil {
		return nil, fmt.Errorf("on-link /32 host route requires IPv4 address, got %q", dstIP)
	}
	dev = strings.TrimSpace(dev)
	if dev == "" {
		return nil, fmt.Errorf("on-link /32 host route requires a device")
	}
	iface, err := net.InterfaceByName(dev)
	if err != nil {
		return nil, fmt.Errorf("route device %q does not exist: %w", dev, err)
	}

	// nlmsghdr (16 bytes) + rtmsg (12 bytes)
	msg := make([]byte, 28)
	msg[16] = uint8(syscall.AF_INET)
	msg[17] = 32 // /32 host route
	msg[18] = 0  // src_len
	msg[19] = 0  // tos
	msg[20] = syscall.RT_TABLE_MAIN
	msg[21] = syscall.RTPROT_STATIC
	msg[22] = syscall.RT_SCOPE_LINK
	msg[23] = syscall.RTN_UNICAST

	msg = addRouteAttr(msg, syscall.RTA_DST, dst4)
	oif := make([]byte, 4)
	binary.NativeEndian.PutUint32(oif, uint32(iface.Index))
	msg = addRouteAttr(msg, syscall.RTA_OIF, oif)

	binary.NativeEndian.PutUint32(msg[0:4], uint32(len(msg)))
	binary.NativeEndian.PutUint16(msg[4:6], uint16(syscall.RTM_NEWROUTE))
	binary.NativeEndian.PutUint16(msg[6:8], uint16(syscall.NLM_F_REQUEST|syscall.NLM_F_CREATE|syscall.NLM_F_REPLACE|syscall.NLM_F_ACK))
	binary.NativeEndian.PutUint32(msg[8:12], nlSeq.Add(1))
	binary.NativeEndian.PutUint32(msg[12:16], uint32(os.Getpid()))
	return msg, nil
}

// buildRouteNetlinkMessage serializes an RTM_NEWROUTE request for
// the given route. It is split out of addRouteNetlink so the
// A-L3 device-binding behaviour is testable without a kernel
// round-trip (the sandbox lacks CAP_NET_ADMIN, so a real route add
// fails with EPERM before the binding question is ever reached).
func buildRouteNetlinkMessage(route EdgeRouteSpec) ([]byte, error) {
	return buildRouteNetlinkMessageFor(route, false)
}

// buildRouteDeleteNetlinkMessage serializes an RTM_DELROUTE request
// for the given route (B2-M7: routes removed from DesiredState are
// deleted from the kernel instead of lingering). It shares the
// builder with the add path; only the message type and flags
// differ, and a missing device is tolerated — the route is gone
// with its device, so the OIF attribute is simply omitted.
func buildRouteDeleteNetlinkMessage(route EdgeRouteSpec) ([]byte, error) {
	return buildRouteNetlinkMessageFor(route, true)
}

func buildRouteNetlinkMessageFor(route EdgeRouteSpec, isDelete bool) ([]byte, error) {
	gwIP := net.ParseIP(strings.TrimSpace(route.Gateway))
	if gwIP == nil {
		return nil, fmt.Errorf("invalid gateway IP: %s", route.Gateway)
	}

	family := uint8(syscall.AF_INET)
	gwBytes := gwIP.To4()
	if gwBytes == nil {
		family = uint8(syscall.AF_INET6)
		gwBytes = gwIP.To16()
	}

	var dstBytes []byte
	dstPrefixLen := uint8(0)
	dst := strings.TrimSpace(route.Destination)
	if !strings.EqualFold(dst, "default") {
		_, ipNet, err := net.ParseCIDR(dst)
		if err != nil {
			return nil, err
		}
		ones, _ := ipNet.Mask.Size()
		dstPrefixLen = uint8(ones)
		if family == uint8(syscall.AF_INET) {
			dstBytes = ipNet.IP.To4()
		} else {
			dstBytes = ipNet.IP.To16()
		}
	}

	// nlmsghdr (16 bytes) + rtmsg (12 bytes)
	msg := make([]byte, 28)
	msg[16] = family
	msg[17] = dstPrefixLen
	msg[18] = 0 // src_len
	msg[19] = 0 // tos
	msg[20] = syscall.RT_TABLE_MAIN
	msg[21] = syscall.RTPROT_STATIC
	msg[22] = syscall.RT_SCOPE_UNIVERSE
	msg[23] = syscall.RTN_UNICAST

	if len(dstBytes) > 0 {
		msg = addRouteAttr(msg, syscall.RTA_DST, dstBytes)
	}
	msg = addRouteAttr(msg, syscall.RTA_GATEWAY, gwBytes)

	if route.Device != "" {
		// A-L3: do not silently install a device-bound route with
		// no device binding when the device does not resolve.
		// (AddRoute checks this first; this keeps the helper
		// fail-closed for any future caller too.) For a delete,
		// a missing device means the route is already gone with
		// it, so omit the OIF and delete by destination + gateway.
		iface, err := net.InterfaceByName(strings.TrimSpace(route.Device))
		if err != nil {
			if !isDelete {
				return nil, fmt.Errorf("route device %q does not exist: %w", route.Device, err)
			}
		} else {
			oif := make([]byte, 4)
			binary.NativeEndian.PutUint32(oif, uint32(iface.Index))
			msg = addRouteAttr(msg, syscall.RTA_OIF, oif)
		}
	}

	binary.NativeEndian.PutUint32(msg[0:4], uint32(len(msg)))
	if isDelete {
		binary.NativeEndian.PutUint16(msg[4:6], uint16(syscall.RTM_DELROUTE))
		binary.NativeEndian.PutUint16(msg[6:8], uint16(syscall.NLM_F_REQUEST|syscall.NLM_F_ACK))
	} else {
		binary.NativeEndian.PutUint16(msg[4:6], uint16(syscall.RTM_NEWROUTE))
		binary.NativeEndian.PutUint16(msg[6:8], uint16(syscall.NLM_F_REQUEST|syscall.NLM_F_CREATE|syscall.NLM_F_REPLACE|syscall.NLM_F_ACK))
	}
	binary.NativeEndian.PutUint32(msg[8:12], nlSeq.Add(1))
	binary.NativeEndian.PutUint32(msg[12:16], uint32(os.Getpid()))

	return msg, nil
}

func sendNetlinkRouteMessage(msg []byte) error {
	fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_RAW|syscall.SOCK_CLOEXEC, syscall.NETLINK_ROUTE)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)

	sa := &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK}
	if err := syscall.Bind(fd, sa); err != nil {
		return err
	}
	tv := syscall.Timeval{Sec: 2, Usec: 0}
	_ = syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &tv)
	if err := syscall.Sendto(fd, msg, 0, sa); err != nil {
		return err
	}

	reply := make([]byte, 4096)
	var n int
	for {
		n, _, err = syscall.Recvfrom(fd, reply, 0)
		if err == syscall.EINTR {
			continue
		}
		break
	}
	if err != nil {
		return err
	}
	if n >= 20 {
		msgType := binary.NativeEndian.Uint16(reply[4:6])
		if msgType == syscall.NLMSG_ERROR {
			errCode := int32(binary.NativeEndian.Uint32(reply[16:20]))
			if errCode != 0 {
				return syscall.Errno(-errCode)
			}
		}
	}
	return nil
}
