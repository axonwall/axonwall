package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultVirtioQgaPortName is the standard QEMU Guest Agent virtio-serial channel name.
	DefaultVirtioQgaPortName = "org.qemu.guest_agent.0"
	// maxQgaFrameBytes bounds inbound JSON-RPC lines to prevent memory exhaustion on malformed input.
	maxQgaFrameBytes = 256 << 10
	// qgaFreezeWatchdogTimeout auto-thaws frozen block filesystems if the host backup client vanishes.
	qgaFreezeWatchdogTimeout = 60 * time.Second
)

// QgaStatusSnapshot summarizes live runtime state of the embedded Zero-Shell QEMU Guest Agent.
type QgaStatusSnapshot struct {
	Active          bool   `json:"active"`
	Device          string `json:"device,omitempty"`
	RequestsHandled uint64 `json:"requestsHandled"`
	FreezeStatus    string `json:"freezeStatus,omitempty"`
}

// GuestSupportedCommand matches the QMP guest-info supported_commands schema.
type GuestSupportedCommand struct {
	Name            string `json:"name"`
	Enabled         bool   `json:"enabled"`
	SuccessResponse bool   `json:"success-response"`
}

// GuestInfoResponse matches the QMP guest-info return schema.
type GuestInfoResponse struct {
	Version           string                  `json:"version"`
	SupportedCommands []GuestSupportedCommand `json:"supported_commands"`
}

// GuestOSInfo matches the QMP guest-get-osinfo return schema.
type GuestOSInfo struct {
	ID            string `json:"id"`
	KernelRelease string `json:"kernel-release"`
	KernelVersion string `json:"kernel-version"`
	Machine       string `json:"machine"`
	Name          string `json:"name"`
	PrettyName    string `json:"pretty-name"`
	Variant       string `json:"variant"`
	VariantID     string `json:"variant-id"`
	Version       string `json:"version"`
	VersionID     string `json:"version-id"`
}

// GuestIPAddress matches the QMP guest-network-get-interfaces ip-addresses entry schema.
type GuestIPAddress struct {
	IPAddress     string `json:"ip-address"`
	IPAddressType string `json:"ip-address-type"`
	Prefix        int    `json:"prefix"`
}

// GuestNetworkInterfaceStats matches the QMP guest-network-get-interfaces statistics schema.
type GuestNetworkInterfaceStats struct {
	RxBytes   uint64 `json:"rx-bytes"`
	RxPackets uint64 `json:"rx-packets"`
	RxErrs    uint64 `json:"rx-errs"`
	RxDropped uint64 `json:"rx-dropped"`
	TxBytes   uint64 `json:"tx-bytes"`
	TxPackets uint64 `json:"tx-packets"`
	TxErrs    uint64 `json:"tx-errs"`
	TxDropped uint64 `json:"tx-dropped"`
}

// GuestNetworkInterface matches the QMP guest-network-get-interfaces return element schema.
type GuestNetworkInterface struct {
	Name            string                      `json:"name"`
	HardwareAddress string                      `json:"hardware-address,omitempty"`
	IPAddresses     []GuestIPAddress            `json:"ip-addresses,omitempty"`
	Statistics      *GuestNetworkInterfaceStats `json:"statistics,omitempty"`
}

// GuestFSInfo matches the QMP guest-get-fsinfo return element schema.
type GuestFSInfo struct {
	Name       string `json:"name"`
	Mountpoint string `json:"mountpoint"`
	Type       string `json:"type"`
	TotalBytes uint64 `json:"total-bytes,omitempty"`
	UsedBytes  uint64 `json:"used-bytes,omitempty"`
}

// GuestTimezone matches the QMP guest-get-timezone return schema.
type GuestTimezone struct {
	Zone   string `json:"zone"`
	Offset int    `json:"offset"`
}

type qgaRequest struct {
	Execute   string          `json:"execute"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

type qgaErrorObj struct {
	Class string `json:"class"`
	Desc  string `json:"desc"`
}

type qgaResponse struct {
	Return any          `json:"return,omitempty"`
	Error  *qgaErrorObj `json:"error,omitempty"`
}

// QgaSystemProvider supplies OS/kernel operations to the protocol handler (injectable for tests).
type QgaSystemProvider interface {
	Hostname() (string, error)
	OSInfo(version string) GuestOSInfo
	NetworkInterfaces() ([]GuestNetworkInterface, error)
	FSInfo() ([]GuestFSInfo, error)
	FreezeStatus() string
	Freeze() (int, error)
	Thaw() (int, error)
	Shutdown(mode string) error
}

// qgaDisabledCommands are explicitly blocked to preserve the Zero-Shell UKI invariant.
var qgaDisabledCommands = map[string]bool{
	"guest-exec":              true,
	"guest-exec-status":       true,
	"guest-file-open":         true,
	"guest-file-close":        true,
	"guest-file-read":         true,
	"guest-file-write":        true,
	"guest-file-seek":         true,
	"guest-file-flush":        true,
	"guest-set-user-password": true,
}

// qgaSupportedCommands returns the full advertised capability list for guest-info.
func qgaSupportedCommands() []GuestSupportedCommand {
	return []GuestSupportedCommand{
		{Name: "guest-sync-delimited", Enabled: true, SuccessResponse: true},
		{Name: "guest-sync", Enabled: true, SuccessResponse: true},
		{Name: "guest-ping", Enabled: true, SuccessResponse: true},
		{Name: "guest-info", Enabled: true, SuccessResponse: true},
		{Name: "guest-get-host-name", Enabled: true, SuccessResponse: true},
		{Name: "guest-get-osinfo", Enabled: true, SuccessResponse: true},
		{Name: "guest-network-get-interfaces", Enabled: true, SuccessResponse: true},
		{Name: "guest-get-time", Enabled: true, SuccessResponse: true},
		{Name: "guest-get-timezone", Enabled: true, SuccessResponse: true},
		{Name: "guest-get-users", Enabled: true, SuccessResponse: true},
		{Name: "guest-get-fsinfo", Enabled: true, SuccessResponse: true},
		{Name: "guest-fsfreeze-status", Enabled: true, SuccessResponse: true},
		{Name: "guest-fsfreeze-freeze", Enabled: true, SuccessResponse: true},
		{Name: "guest-fsfreeze-thaw", Enabled: true, SuccessResponse: true},
		{Name: "guest-shutdown", Enabled: true, SuccessResponse: false},
		// Explicitly disabled for Zero-Shell NGFW security posture:
		{Name: "guest-exec", Enabled: false, SuccessResponse: true},
		{Name: "guest-exec-status", Enabled: false, SuccessResponse: true},
		{Name: "guest-file-open", Enabled: false, SuccessResponse: true},
		{Name: "guest-file-close", Enabled: false, SuccessResponse: true},
		{Name: "guest-file-read", Enabled: false, SuccessResponse: true},
		{Name: "guest-file-write", Enabled: false, SuccessResponse: true},
		{Name: "guest-file-seek", Enabled: false, SuccessResponse: true},
		{Name: "guest-file-flush", Enabled: false, SuccessResponse: true},
		{Name: "guest-set-user-password", Enabled: false, SuccessResponse: true},
	}
}

// QgaHandler dispatches QMP/QGA JSON-RPC commands using a QgaSystemProvider.
type QgaHandler struct {
	version  string
	provider QgaSystemProvider
	requests atomic.Uint64
}

// NewQgaHandler constructs a QGA JSON-RPC command dispatcher.
func NewQgaHandler(version string, provider QgaSystemProvider) *QgaHandler {
	if strings.TrimSpace(version) == "" {
		version = "0.0.0"
	}
	return &QgaHandler{version: version, provider: provider}
}

// RequestsHandled returns the total number of QGA JSON-RPC requests dispatched.
func (h *QgaHandler) RequestsHandled() uint64 {
	if h == nil {
		return 0
	}
	return h.requests.Load()
}

// HandleLine parses a single JSON-RPC line and returns the wire response bytes (including trailing '\n')
// or nil when no response should be sent (e.g., successful guest-shutdown).
func (h *QgaHandler) HandleLine(line []byte) []byte {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return nil
	}
	h.requests.Add(1)

	var req qgaRequest
	if err := json.Unmarshal(trimmed, &req); err != nil {
		return encodeQgaError("GenericError", fmt.Sprintf("JSON parse error: %v", err), false)
	}
	if req.Execute == "" {
		return encodeQgaError("GenericError", "missing 'execute' field", false)
	}

	if qgaDisabledCommands[req.Execute] {
		return encodeQgaError("CommandDisabled", fmt.Sprintf("command %s has been disabled by Zero-Shell UKI policy", req.Execute), false)
	}

	switch req.Execute {
	case "guest-sync-delimited":
		var args struct {
			ID int64 `json:"id"`
		}
		if err := json.Unmarshal(req.Arguments, &args); err != nil {
			return encodeQgaError("InvalidParameterType", fmt.Sprintf("invalid guest-sync-delimited arguments: %v", err), false)
		}
		return encodeQgaReturn(args.ID, true)

	case "guest-sync":
		var args struct {
			ID int64 `json:"id"`
		}
		if err := json.Unmarshal(req.Arguments, &args); err != nil {
			return encodeQgaError("InvalidParameterType", fmt.Sprintf("invalid guest-sync arguments: %v", err), false)
		}
		return encodeQgaReturn(args.ID, false)

	case "guest-ping":
		return encodeQgaReturn(map[string]any{}, false)

	case "guest-info":
		return encodeQgaReturn(GuestInfoResponse{
			Version:           h.version,
			SupportedCommands: qgaSupportedCommands(),
		}, false)

	case "guest-get-host-name":
		host, err := h.provider.Hostname()
		if err != nil {
			return encodeQgaError("GenericError", err.Error(), false)
		}
		return encodeQgaReturn(map[string]string{"host-name": host}, false)

	case "guest-get-osinfo":
		return encodeQgaReturn(h.provider.OSInfo(h.version), false)

	case "guest-network-get-interfaces":
		ifaces, err := h.provider.NetworkInterfaces()
		if err != nil {
			return encodeQgaError("GenericError", err.Error(), false)
		}
		if ifaces == nil {
			ifaces = []GuestNetworkInterface{}
		}
		return encodeQgaReturn(ifaces, false)

	case "guest-get-time":
		return encodeQgaReturn(time.Now().UnixNano(), false)

	case "guest-get-timezone":
		return encodeQgaReturn(GuestTimezone{Zone: "UTC", Offset: 0}, false)

	case "guest-get-users":
		return encodeQgaReturn([]any{}, false)

	case "guest-get-fsinfo":
		info, err := h.provider.FSInfo()
		if err != nil {
			return encodeQgaError("GenericError", err.Error(), false)
		}
		if info == nil {
			info = []GuestFSInfo{}
		}
		return encodeQgaReturn(info, false)

	case "guest-fsfreeze-status":
		return encodeQgaReturn(h.provider.FreezeStatus(), false)

	case "guest-fsfreeze-freeze":
		count, err := h.provider.Freeze()
		if err != nil {
			return encodeQgaError("GenericError", err.Error(), false)
		}
		return encodeQgaReturn(count, false)

	case "guest-fsfreeze-thaw":
		count, err := h.provider.Thaw()
		if err != nil {
			return encodeQgaError("GenericError", err.Error(), false)
		}
		return encodeQgaReturn(count, false)

	case "guest-shutdown":
		var args struct {
			Mode string `json:"mode"`
		}
		if len(bytes.TrimSpace(req.Arguments)) > 0 {
			if err := json.Unmarshal(req.Arguments, &args); err != nil {
				return encodeQgaError("InvalidParameterType", fmt.Sprintf("invalid guest-shutdown arguments: %v", err), false)
			}
		}
		mode := strings.ToLower(strings.TrimSpace(args.Mode))
		if mode == "" {
			mode = "powerdown"
		}
		switch mode {
		case "powerdown", "halt", "reboot":
			if err := h.provider.Shutdown(mode); err != nil {
				return encodeQgaError("GenericError", err.Error(), false)
			}
			// QGA spec: guest-shutdown has success-response: false.
			return nil
		default:
			return encodeQgaError("GenericError", fmt.Sprintf("unsupported shutdown mode %q", args.Mode), false)
		}

	default:
		return encodeQgaError("CommandNotFound", fmt.Sprintf("The command %s has not been found", req.Execute), false)
	}
}

func encodeQgaReturn(val any, sentinel bool) []byte {
	var buf bytes.Buffer
	if sentinel {
		buf.WriteByte(0xff)
	}
	b, err := json.Marshal(qgaResponse{Return: val})
	if err != nil {
		return encodeQgaError("GenericError", err.Error(), sentinel)
	}
	buf.Write(b)
	buf.WriteByte('\n')
	return buf.Bytes()
}

func encodeQgaError(class, desc string, sentinel bool) []byte {
	var buf bytes.Buffer
	if sentinel {
		buf.WriteByte(0xff)
	}
	b, _ := json.Marshal(map[string]qgaErrorObj{
		"error": {Class: class, Desc: desc},
	})
	buf.Write(b)
	buf.WriteByte('\n')
	return buf.Bytes()
}

// ServeQgaStream reads QGA JSON-RPC messages from rw (respecting 0xFF sync delimiters)
// and writes responses until EOF, read/write error, or context cancellation.
func ServeQgaStream(ctx context.Context, rw io.ReadWriter, handler *QgaHandler) error {
	reader := bufio.NewReaderSize(rw, 4096)
	var lineBuf []byte
	droppingOversized := false

	for {
		if ctx != nil {
			select {
			case <-ctx.Done():
				return ctx.Err()
			default:
			}
		}

		b, err := reader.ReadByte()
		if err != nil {
			return err
		}

		// QGA 0xFF sentinel resets framing and discards any partial preceding bytes.
		if b == 0xff {
			lineBuf = lineBuf[:0]
			droppingOversized = false
			continue
		}

		if b == '\n' || b == '\r' {
			if droppingOversized {
				lineBuf = lineBuf[:0]
				droppingOversized = false
				resp := encodeQgaError("GenericError", "request exceeded maximum frame size", false)
				if _, wErr := rw.Write(resp); wErr != nil {
					return wErr
				}
				continue
			}
			if len(lineBuf) == 0 {
				continue
			}
			resp := handler.HandleLine(lineBuf)
			lineBuf = lineBuf[:0]
			if len(resp) > 0 {
				if _, wErr := rw.Write(resp); wErr != nil {
					return wErr
				}
			}
			continue
		}

		if droppingOversized {
			continue
		}
		if len(lineBuf) >= maxQgaFrameBytes {
			lineBuf = lineBuf[:0]
			droppingOversized = true
			continue
		}
		lineBuf = append(lineBuf, b)
	}
}

// collectHostNetworkInterfaces reads live interfaces, MACs, IPv4/IPv6 CIDRs, and sysfs statistics.
func collectHostNetworkInterfaces() ([]GuestNetworkInterface, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	out := make([]GuestNetworkInterface, 0, len(ifaces))
	for _, iface := range ifaces {
		entry := GuestNetworkInterface{
			Name:            iface.Name,
			HardwareAddress: iface.HardwareAddr.String(),
		}
		if addrs, aErr := iface.Addrs(); aErr == nil {
			for _, addr := range addrs {
				ipNet, ok := addr.(*net.IPNet)
				if !ok || ipNet.IP == nil {
					continue
				}
				ones, _ := ipNet.Mask.Size()
				ipType := "ipv6"
				ipStr := ipNet.IP.String()
				if ip4 := ipNet.IP.To4(); ip4 != nil {
					ipType = "ipv4"
					ipStr = ip4.String()
				}
				entry.IPAddresses = append(entry.IPAddresses, GuestIPAddress{
					IPAddress:     ipStr,
					IPAddressType: ipType,
					Prefix:        ones,
				})
			}
		}
		if stats := readSysfsNetStats("/sys/class/net/" + iface.Name + "/statistics"); stats != nil {
			entry.Statistics = stats
		}
		out = append(out, entry)
	}
	return out, nil
}

func readSysfsNetStats(dir string) *GuestNetworkInterfaceStats {
	readU64 := func(name string) (uint64, bool) {
		raw, err := os.ReadFile(dir + "/" + name)
		if err != nil {
			return 0, false
		}
		v, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
		if err != nil {
			return 0, false
		}
		return v, true
	}
	rxB, ok := readU64("rx_bytes")
	if !ok {
		return nil
	}
	rxP, _ := readU64("rx_packets")
	rxE, _ := readU64("rx_errors")
	rxD, _ := readU64("rx_dropped")
	txB, _ := readU64("tx_bytes")
	txP, _ := readU64("tx_packets")
	txE, _ := readU64("tx_errors")
	txD, _ := readU64("tx_dropped")
	return &GuestNetworkInterfaceStats{
		RxBytes:   rxB,
		RxPackets: rxP,
		RxErrs:    rxE,
		RxDropped: rxD,
		TxBytes:   txB,
		TxPackets: txP,
		TxErrs:    txE,
		TxDropped: txD,
	}
}

func buildDefaultOSInfo(version, kernelRelease, kernelVersion string) GuestOSInfo {
	if kernelRelease == "" {
		if raw, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
			kernelRelease = strings.TrimSpace(string(raw))
		}
	}
	if kernelVersion == "" {
		if raw, err := os.ReadFile("/proc/sys/kernel/version"); err == nil {
			kernelVersion = strings.TrimSpace(string(raw))
		}
	}
	return GuestOSInfo{
		ID:            "eluvixos",
		Name:          "EluvixOS Edge UKI",
		PrettyName:    "EluvixOS Zero-Shell Edge UKI " + version,
		Version:       version,
		VersionID:     version,
		Variant:       "Zero-Shell Edge NGFW UKI",
		VariantID:     "edge-uki",
		KernelRelease: kernelRelease,
		KernelVersion: kernelVersion,
		Machine:       runtime.GOARCH,
	}
}

// Package-level active QGA daemon reference so CollectMetrics() can report QGA liveness.
var (
	activeQgaMu     sync.RWMutex
	activeQgaDaemon *QgaDaemon
)

func setActiveQgaDaemon(d *QgaDaemon) {
	activeQgaMu.Lock()
	activeQgaDaemon = d
	activeQgaMu.Unlock()
}

// ActiveQgaStatus returns the current status snapshot of the process-wide QGA daemon (if started).
func ActiveQgaStatus() QgaStatusSnapshot {
	activeQgaMu.RLock()
	d := activeQgaDaemon
	activeQgaMu.RUnlock()
	if d == nil {
		return QgaStatusSnapshot{FreezeStatus: "thawed"}
	}
	return d.Status()
}

// QgaDaemon supervises the Zero-Shell pure-Go QEMU Guest Agent on a virtio-serial port.
type QgaDaemon struct {
	handler *QgaHandler
	active  atomic.Bool
	device  atomic.Value // string
	cancel  context.CancelFunc
	done    chan struct{}
	logger  *slog.Logger
	getFreezeStatus func() string
}

// Active reports whether a virtio-serial QGA port is currently open and serving.
func (d *QgaDaemon) Active() bool {
	if d == nil {
		return false
	}
	return d.active.Load()
}

// DevicePath returns the currently attached virtio-serial device path (if any).
func (d *QgaDaemon) DevicePath() string {
	if d == nil {
		return ""
	}
	if v, ok := d.device.Load().(string); ok {
		return v
	}
	return ""
}

// RequestsHandled returns the total number of QGA JSON-RPC requests served.
func (d *QgaDaemon) RequestsHandled() uint64 {
	if d == nil || d.handler == nil {
		return 0
	}
	return d.handler.RequestsHandled()
}

// Status returns a snapshot of the daemon's live state.
func (d *QgaDaemon) Status() QgaStatusSnapshot {
	if d == nil {
		return QgaStatusSnapshot{FreezeStatus: "thawed"}
	}
	freezeStatus := "thawed"
	if d.getFreezeStatus != nil {
		freezeStatus = d.getFreezeStatus()
	}
	return QgaStatusSnapshot{
		Active:          d.Active(),
		Device:          d.DevicePath(),
		RequestsHandled: d.RequestsHandled(),
		FreezeStatus:    freezeStatus,
	}
}

// Stop cancels the QGA supervisor loop.
func (d *QgaDaemon) Stop() {
	if d == nil || d.cancel == nil {
		return
	}
	d.cancel()
	select {
	case <-d.done:
	case <-time.After(2 * time.Second):
	}
}

var errQgaNoPort = errors.New("no org.qemu.guest_agent.0 virtio-serial port found")
