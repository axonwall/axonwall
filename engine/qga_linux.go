//go:build linux

package engine

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	ioctlFIFreeze = 0xc0045877 // _IOWR('X', 119, int)
	ioctlFIThaw   = 0xc0045878 // _IOWR('X', 120, int)
)

const (
	linuxRebootCmdPowerOff = 0x4321fedc
	linuxRebootCmdHalt     = 0xcdef0123
	linuxRebootCmdRestart  = 0x01234567
)

var qgaPseudoFSTypes = map[string]bool{
	"proc":       true,
	"sysfs":      true,
	"devtmpfs":   true,
	"devpts":     true,
	"tmpfs":      true,
	"ramfs":      true,
	"rootfs":     true,
	"cgroup":     true,
	"cgroup2":    true,
	"pstore":     true,
	"bpf":        true,
	"tracefs":    true,
	"debugfs":    true,
	"securityfs": true,
	"efivarfs":   true,
	"configfs":   true,
	"hugetlbfs":  true,
	"mqueue":     true,
	"fusectl":    true,
	"nsfs":       true,
	"overlay":    true,
	"squashfs":   true,
}

// DiscoverVirtioQgaPort locates /dev/vportNpM for org.qemu.guest_agent.0 via sysfs
// and creates /dev/virtio-ports/org.qemu.guest_agent.0 -> ../<vport> if absent (no udev in UKI).
func DiscoverVirtioQgaPort(sysVirtioDir, devDir string) (string, error) {
	if sysVirtioDir == "" {
		sysVirtioDir = "/sys/class/virtio-ports"
	}
	if devDir == "" {
		devDir = "/dev"
	}
	entries, err := os.ReadDir(sysVirtioDir)
	if err == nil {
		for _, e := range entries {
			namePath := filepath.Join(sysVirtioDir, e.Name(), "name")
			raw, rErr := os.ReadFile(namePath)
			if rErr != nil {
				continue
			}
			if strings.TrimSpace(string(raw)) != DefaultVirtioQgaPortName {
				continue
			}
			devPath := filepath.Join(devDir, e.Name())
			if _, sErr := os.Stat(devPath); sErr != nil {
				continue
			}
			symlinkDir := filepath.Join(devDir, "virtio-ports")
			symlinkPath := filepath.Join(symlinkDir, DefaultVirtioQgaPortName)
			if err := os.MkdirAll(symlinkDir, 0o755); err == nil {
				if _, lErr := os.Lstat(symlinkPath); os.IsNotExist(lErr) {
					_ = os.Symlink("../"+e.Name(), symlinkPath)
				}
			}
			return devPath, nil
		}
	}
	fallback := filepath.Join(devDir, "virtio-ports", DefaultVirtioQgaPortName)
	if _, err := os.Stat(fallback); err == nil {
		return fallback, nil
	}
	return "", errQgaNoPort
}

type linuxQgaProvider struct {
	satIDFn      func() string
	mu           sync.Mutex
	frozenPaths  []string
	thawTimer    *time.Timer
	shutdownOnce sync.Once
}

func (p *linuxQgaProvider) Hostname() (string, error) {
	if h, err := os.Hostname(); err == nil && strings.TrimSpace(h) != "" && h != "(none)" {
		return strings.TrimSpace(h), nil
	}
	if p.satIDFn != nil {
		if id := strings.TrimSpace(p.satIDFn()); id != "" {
			return id, nil
		}
	}
	return "eluvixos-edge-uki", nil
}

func (p *linuxQgaProvider) OSInfo(version string) GuestOSInfo {
	return buildDefaultOSInfo(version, "", "")
}

func (p *linuxQgaProvider) NetworkInterfaces() ([]GuestNetworkInterface, error) {
	return collectHostNetworkInterfaces()
}

func (p *linuxQgaProvider) FSInfo() ([]GuestFSInfo, error) {
	mounts, err := readMountinfo("/proc/self/mountinfo")
	if err != nil {
		return []GuestFSInfo{}, nil
	}
	out := make([]GuestFSInfo, 0, len(mounts))
	for _, m := range mounts {
		info := GuestFSInfo{
			Name:       m.source,
			Mountpoint: m.mountpoint,
			Type:       m.fsType,
		}
		var st syscall.Statfs_t
		if sErr := syscall.Statfs(m.mountpoint, &st); sErr == nil && st.Bsize > 0 {
			bsize := uint64(st.Bsize)
			info.TotalBytes = st.Blocks * bsize
			info.UsedBytes = (st.Blocks - st.Bfree) * bsize
		}
		out = append(out, info)
	}
	return out, nil
}

type mountEntry struct {
	mountpoint string
	fsType     string
	source     string
}

func readMountinfo(path string) ([]mountEntry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var out []mountEntry
	seen := make(map[string]bool)
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		sep := strings.Index(line, " - ")
		if sep < 0 {
			continue
		}
		left := strings.Fields(line[:sep])
		right := strings.Fields(line[sep+3:])
		if len(left) < 5 || len(right) < 2 {
			continue
		}
		mp := left[4]
		fsType := right[0]
		source := right[1]
		if qgaPseudoFSTypes[fsType] || seen[mp] {
			continue
		}
		seen[mp] = true
		out = append(out, mountEntry{
			mountpoint: mp,
			fsType:     fsType,
			source:     source,
		})
	}
	return out, scanner.Err()
}

func (p *linuxQgaProvider) FreezeStatus() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.frozenPaths) > 0 {
		return "frozen"
	}
	return "thawed"
}

func (p *linuxQgaProvider) Freeze() (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.frozenPaths) > 0 {
		return len(p.frozenPaths), nil
	}
	mounts, err := readMountinfo("/proc/self/mountinfo")
	if err != nil {
		return 0, nil
	}
	var frozen []string
	var zero int32
	for _, m := range mounts {
		fd, oErr := syscall.Open(m.mountpoint, syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
		if oErr != nil {
			continue
		}
		_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), ioctlFIFreeze, uintptr(unsafe.Pointer(&zero)))
		_ = syscall.Close(fd)
		if errno == 0 {
			frozen = append(frozen, m.mountpoint)
		}
	}
	if len(frozen) > 0 {
		p.frozenPaths = frozen
		if p.thawTimer != nil {
			p.thawTimer.Stop()
		}
		p.thawTimer = time.AfterFunc(qgaFreezeWatchdogTimeout, func() {
			_, _ = p.Thaw()
		})
	}
	return len(frozen), nil
}

func (p *linuxQgaProvider) Thaw() (int, error) {
	p.mu.Lock()
	paths := p.frozenPaths
	p.frozenPaths = nil
	if p.thawTimer != nil {
		p.thawTimer.Stop()
		p.thawTimer = nil
	}
	p.mu.Unlock()

	thawed := 0
	var zero int32
	for _, mp := range paths {
		fd, oErr := syscall.Open(mp, syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
		if oErr != nil {
			continue
		}
		_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), ioctlFIThaw, uintptr(unsafe.Pointer(&zero)))
		_ = syscall.Close(fd)
		if errno == 0 || errno == syscall.EINVAL {
			thawed++
		}
	}
	return thawed, nil
}

func (p *linuxQgaProvider) Shutdown(mode string) error {
	var cmd int
	switch mode {
	case "powerdown":
		cmd = linuxRebootCmdPowerOff
	case "halt":
		cmd = linuxRebootCmdHalt
	case "reboot":
		cmd = linuxRebootCmdRestart
	default:
		return fmt.Errorf("unsupported shutdown mode %q", mode)
	}
	p.shutdownOnce.Do(func() {
		go func() {
			time.Sleep(100 * time.Millisecond)
			syscall.Sync()
			_ = syscall.Reboot(cmd)
		}()
	})
	return nil
}

// StartQemuGuestAgent starts the background Zero-Shell pure-Go QEMU Guest Agent supervisor.
// On bare-metal SKUs without org.qemu.guest_agent.0 it stays quietly idle with zero error logs.
func StartQemuGuestAgent(ctx context.Context, version string, satIDFn func() string) *QgaDaemon {
	if ctx == nil {
		ctx = context.Background()
	}
	subCtx, cancel := context.WithCancel(ctx)
	provider := &linuxQgaProvider{satIDFn: satIDFn}
	handler := NewQgaHandler(version, provider)
	d := &QgaDaemon{
		handler:         handler,
		cancel:          cancel,
		done:            make(chan struct{}),
		logger:          slog.Default(),
		getFreezeStatus: provider.FreezeStatus,
	}
	setActiveQgaDaemon(d)

	go d.runLoop(subCtx)
	return d
}

func (d *QgaDaemon) runLoop(ctx context.Context) {
	defer close(d.done)
	defer d.active.Store(false)

	var lastDev string
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		devPath, err := DiscoverVirtioQgaPort("/sys/class/virtio-ports", "/dev")
		if err != nil {
			d.active.Store(false)
			d.device.Store("")
			if !sleepCtx(ctx, 5*time.Second) {
				return
			}
			continue
		}

		f, err := os.OpenFile(devPath, os.O_RDWR|syscall.O_NOCTTY, 0)
		if err != nil {
			d.active.Store(false)
			if !sleepCtx(ctx, 2*time.Second) {
				return
			}
			continue
		}

		d.device.Store(devPath)
		d.active.Store(true)
		if devPath != lastDev {
			d.logger.Info("Zero-Shell QEMU Guest Agent listening on virtio-serial port", "device", devPath, "port", DefaultVirtioQgaPortName)
			lastDev = devPath
		}

		// Close file on context cancel so blocked ReadByte wakes immediately.
		stopClose := make(chan struct{})
		go func() {
			select {
			case <-ctx.Done():
				_ = f.Close()
			case <-stopClose:
			}
		}()

		err = ServeQgaStream(ctx, f, d.handler)
		close(stopClose)
		_ = f.Close()

		if ctx.Err() != nil {
			return
		}
		// Virtio-serial returns EOF when the host disconnects the UNIX socket; reopen quickly.
		if err != nil && !errors.Is(err, io.EOF) {
			d.logger.Debug("QEMU Guest Agent stream reset", "device", devPath, "error", err)
		}
		if !sleepCtx(ctx, 250*time.Millisecond) {
			return
		}
	}
}

func sleepCtx(ctx context.Context, dur time.Duration) bool {
	t := time.NewTimer(dur)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
