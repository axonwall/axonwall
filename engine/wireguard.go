package engine

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
)

type WireGuardPeer struct {
	PublicKey    string `json:"publicKey"`
	Endpoint     string `json:"endpoint"`
	AllowedIPs   string `json:"allowedIps"`
	KeepAliveSec int    `json:"keepAliveSec"`
}

type WireGuardConfig struct {
	InterfaceName string          `json:"interfaceName"` // e.g. "wg-axon0"
	TunnelIP      string          `json:"tunnelIp"`      // e.g. "10.99.0.2/24"
	ListenPort    int             `json:"listenPort"`
	PrivateKey    string          `json:"privateKey"`
	Peers         []WireGuardPeer `json:"peers"`
}

type WireGuardEngine struct{}

func NewWireGuardEngine() *WireGuardEngine {
	return &WireGuardEngine{}
}

// ValidateWireGuardConfig rejects out-of-range port / keepalive values.
// Audit C9: ListenPort and PersistentKeepalive were silently truncated to
// uint16 (70000 became 4464, -1 became 65535), so a misconfigured or
// malicious hub payload bound the mesh to an unintended port instead of
// failing. A ListenPort of 0 still means "use the default 51820".
func ValidateWireGuardConfig(cfg WireGuardConfig) error {
	if cfg.ListenPort < 0 || cfg.ListenPort > 65535 {
		return fmt.Errorf("invalid wireguard listen port %d (must be 0 for default, or 1..65535)", cfg.ListenPort)
	}
	for i, p := range cfg.Peers {
		if p.KeepAliveSec < 0 || p.KeepAliveSec > 65535 {
			return fmt.Errorf("invalid wireguard peer[%d] keepalive %d (must be 0..65535)", i, p.KeepAliveSec)
		}
	}
	return nil
}

// ConfigureMesh creates or updates the WireGuard SD-WAN tunnel using wg syncconf
func (w *WireGuardEngine) ConfigureMesh(cfg WireGuardConfig) error {
	if err := ValidateWireGuardConfig(cfg); err != nil {
		return err
	}
	if cfg.InterfaceName == "" {
		cfg.InterfaceName = "wg-axon0"
	}
	if !validRadioRegex.MatchString(cfg.InterfaceName) || strings.Contains(cfg.InterfaceName, "..") || strings.Contains(cfg.InterfaceName, "/") || strings.HasPrefix(cfg.InterfaceName, "-") {
		return fmt.Errorf("invalid wireguard interface name: %s", cfg.InterfaceName)
	}
	if cfg.ListenPort == 0 {
		cfg.ListenPort = 51820
	}
	// A-L39: an empty TunnelIP used to flow through to
	// ConfigureInterface, which skips address assignment for an
	// empty address and returns nil — the mesh reported success
	// for a tunnel interface with no IP, so no mesh traffic could
	// flow. (A malformed TunnelIP is already caught by
	// ValidateInterfaceSpec; only the empty case slipped through.)
	if strings.TrimSpace(cfg.TunnelIP) == "" {
		return fmt.Errorf("wireguard tunnel IP is required: an empty tunnelIp would leave the mesh interface unnumbered")
	}

	importStrings := []string{cfg.InterfaceName, cfg.TunnelIP, cfg.PrivateKey}
	for _, p := range cfg.Peers {
		importStrings = append(importStrings, p.PublicKey, p.Endpoint, p.AllowedIPs)
	}

	for _, s := range importStrings {
		if bytes.Contains([]byte(s), []byte("\n")) || bytes.Contains([]byte(s), []byte("\r")) {
			return fmt.Errorf("invalid wireguard configuration: newlines are not allowed")
		}
	}

	slog.Info("Configuring WireGuard SD-Branch mesh...", "interface", cfg.InterfaceName, "tunnelIp", cfg.TunnelIP, "peers", len(cfg.Peers))

	// 1. Primary path: Pure-Go RTNETLINK + Generic Netlink ("wireguard" WG_CMD_SET_DEVICE)
	// Requires zero /usr/bin/wg, /usr/bin/wg-quick, or /sbin/ip binaries in the Edge UKI.
	if nlErr := ConfigureWireGuardNetlink(cfg); nlErr == nil {
		slog.Info("WireGuard mesh configured via native Generic Netlink", "interface", cfg.InterfaceName, "tunnelIp", cfg.TunnelIP)
		return nil
	} else {
		slog.Debug("Native WireGuard Generic Netlink note, checking wg/wg-quick fallback", "note", nlErr)
		if _, lookErr := exec.LookPath("wg"); lookErr != nil {
			return fmt.Errorf("native WireGuard Generic Netlink failed (%w) and no wg binary installed", nlErr)
		}
	}

	var wgQuickConf bytes.Buffer
	wgQuickConf.WriteString(fmt.Sprintf("[Interface]\nPrivateKey = %s\nAddress = %s\nListenPort = %d\n\n", cfg.PrivateKey, cfg.TunnelIP, cfg.ListenPort))

	var wgSyncConf bytes.Buffer
	wgSyncConf.WriteString(fmt.Sprintf("[Interface]\nPrivateKey = %s\nListenPort = %d\n\n", cfg.PrivateKey, cfg.ListenPort))

	for _, p := range cfg.Peers {
		keepAlive := p.KeepAliveSec
		if keepAlive == 0 {
			keepAlive = 25
		}
		// Audit C9: negative / >65535 keepalives are rejected by
		// ValidateWireGuardConfig at the top of ConfigureMesh.

		peerSection := fmt.Sprintf("[Peer]\nPublicKey = %s\nAllowedIPs = %s\nPersistentKeepalive = %d\n", p.PublicKey, p.AllowedIPs, keepAlive)
		if p.Endpoint != "" {
			peerSection += fmt.Sprintf("Endpoint = %s\n", p.Endpoint)
		}
		peerSection += "\n"

		wgQuickConf.WriteString(peerSection)
		wgSyncConf.WriteString(peerSection)
	}

	confPath := fmt.Sprintf("/etc/wireguard/%s.conf", cfg.InterfaceName)
	syncConfPath := fmt.Sprintf("/etc/wireguard/%s.sync.conf", cfg.InterfaceName)

	if err := os.MkdirAll("/etc/wireguard", 0700); err != nil {
		return fmt.Errorf("failed to create /etc/wireguard: %w", err)
	}

	if err := os.WriteFile(confPath, wgQuickConf.Bytes(), 0600); err != nil {
		return fmt.Errorf("failed to write WireGuard wg-quick config: %w", err)
	}
	if err := os.WriteFile(syncConfPath, wgSyncConf.Bytes(), 0600); err != nil {
		return fmt.Errorf("failed to write WireGuard sync config: %w", err)
	}

	// Check if interface exists
	if err := exec.Command("ip", "link", "show", cfg.InterfaceName).Run(); err != nil {
		// Interface does not exist, use wg-quick up
		slog.Info("WireGuard interface not found, bringing up via wg-quick")
		cmd := exec.Command("wg-quick", "up", confPath)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("wg-quick up failed: %w, stderr: %s", err, stderr.String())
		}
	} else {
		// Interface exists, use wg syncconf
		slog.Info("WireGuard interface exists, synchronizing config via wg syncconf")
		cmd := exec.Command("wg", "syncconf", cfg.InterfaceName, syncConfPath)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("wg syncconf failed: %w, stderr: %s", err, stderr.String())
		}
	}

	slog.Info("WireGuard mesh synchronized successfully")
	return nil
}
