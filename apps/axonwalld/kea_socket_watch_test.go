package main

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestKeaMissingRunningInterfaceSockets(t *testing.T) {
	tmpDir := t.TempDir()
	keaConfPath := filepath.Join(tmpDir, "kea-dhcp4.conf")
	udpPath := filepath.Join(tmpDir, "udp")
	sysfsRoot := filepath.Join(tmpDir, "net")

	keaConf := `{
  "Dhcp4": {
    "interfaces-config": {
      "interfaces": ["br-lan", "enp5s0", "enp4s0"],
      "dhcp-socket-type": "raw"
    }
  }
}`
	if err := os.WriteFile(keaConfPath, []byte(keaConf), 0644); err != nil {
		t.Fatal(err)
	}

	// Only 10.11.5.2 (02050B0A:0043) is bound on UDP port 67.
	procUDP := `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode ref pointer drops
   10: 02050B0A:0043 00000000:0000 07 00000000:00000000 00:00000000 00000000   108        0 12345 2 0000000000000000 0
`
	if err := os.WriteFile(udpPath, []byte(procUDP), 0644); err != nil {
		t.Fatal(err)
	}

	for dev, carrier := range map[string]string{
		"br-lan": "1\n",
		"enp4s0": "1\n",
		"enp5s0": "0\n",
	} {
		dir := filepath.Join(sysfsRoot, dev)
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "carrier"), []byte(carrier), 0644); err != nil {
			t.Fatal(err)
		}
	}

	lookup := func(name string) (*net.Interface, []net.Addr, error) {
		switch name {
		case "br-lan":
			return &net.Interface{Name: "br-lan", Flags: net.FlagUp | net.FlagRunning | net.FlagBroadcast},
				[]net.Addr{&net.IPNet{IP: net.ParseIP("10.11.5.2"), Mask: net.CIDRMask(24, 32)}},
				nil
		case "enp4s0":
			return &net.Interface{Name: "enp4s0", Flags: net.FlagUp | net.FlagRunning | net.FlagBroadcast},
				[]net.Addr{&net.IPNet{IP: net.ParseIP("10.11.7.1"), Mask: net.CIDRMask(24, 32)}},
				nil
		case "enp5s0":
			// Interface is admin UP with static IP, but link/carrier is unplugged (FlagRunning=0, carrier=0).
			return &net.Interface{Name: "enp5s0", Flags: net.FlagUp | net.FlagBroadcast},
				[]net.Addr{&net.IPNet{IP: net.ParseIP("10.11.6.1"), Mask: net.CIDRMask(24, 32)}},
				nil
		default:
			return nil, nil, fmt.Errorf("unknown iface %s", name)
		}
	}

	missing := keaMissingRunningInterfaceSockets(keaConfPath, udpPath, sysfsRoot, lookup)
	if !slices.Equal(missing, []string{"enp4s0"}) {
		t.Fatalf("missing = %v, want [enp4s0] (must ignore unplugged enp5s0)", missing)
	}

	// Once 10.11.7.1 (01070B0A:0043) is also bound in /proc/net/udp, nothing is missing.
	procUDPBoth := procUDP + "   11: 01070B0A:0043 00000000:0000 07 00000000:00000000 00:00000000 00000000   108        0 12346 2 0000000000000000 0\n"
	if err := os.WriteFile(udpPath, []byte(procUDPBoth), 0644); err != nil {
		t.Fatal(err)
	}
	missingAfter := keaMissingRunningInterfaceSockets(keaConfPath, udpPath, sysfsRoot, lookup)
	if len(missingAfter) != 0 {
		t.Fatalf("missingAfter = %v, want empty once br-lan and enp4s0 are bound", missingAfter)
	}

	// A stray 0.0.0.0:67 (e.g. lxc-net dnsmasq on lxcbr0) must NOT mask missing per-interface Kea sockets
	// when Kea interfaces are explicit (not "*").
	procUDPWildcardAndLan := procUDP + "   12: 00000000:0043 00000000:0000 07 00000000:00000000 00:00000000 00000000   101        0 12347 2 0000000000000000 0\n"
	if err := os.WriteFile(udpPath, []byte(procUDPWildcardAndLan), 0644); err != nil {
		t.Fatal(err)
	}
	missingWithStrayWildcard := keaMissingRunningInterfaceSockets(keaConfPath, udpPath, sysfsRoot, lookup)
	if !slices.Equal(missingWithStrayWildcard, []string{"enp4s0"}) {
		t.Fatalf("missingWithStrayWildcard = %v, want [enp4s0]", missingWithStrayWildcard)
	}

	// When interfaces is "*", 00000000:0043 covers it and returns nil.
	keaWildcardConf := `{
  "Dhcp4": {
    "interfaces-config": {
      "interfaces": ["*"],
      "dhcp-socket-type": "raw"
    }
  }
}`
	if err := os.WriteFile(keaConfPath, []byte(keaWildcardConf), 0644); err != nil {
		t.Fatal(err)
	}
	if missingWild := keaMissingRunningInterfaceSockets(keaConfPath, udpPath, sysfsRoot, lookup); len(missingWild) != 0 {
		t.Fatalf("missingWild = %v, want empty when interfaces is [*] and 00000000:0043 is bound", missingWild)
	}
}

func TestCleanStaleKeaLeasePidFile(t *testing.T) {
	tmpDir := t.TempDir()

	// 1. Empty PID file is removed
	emptyPid := filepath.Join(tmpDir, "empty.pid")
	if err := os.WriteFile(emptyPid, []byte(""), 0644); err != nil {
		t.Fatal(err)
	}
	cleanStaleKeaLeasePidFile(emptyPid, func(int) bool { return true })
	if _, err := os.Stat(emptyPid); !os.IsNotExist(err) {
		t.Fatalf("expected empty pid file to be removed, stat err = %v", err)
	}

	// 2. Non-numeric / negative / zero PID files are removed
	badPid := filepath.Join(tmpDir, "bad.pid")
	if err := os.WriteFile(badPid, []byte("not-a-pid\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cleanStaleKeaLeasePidFile(badPid, func(int) bool { return true })
	if _, err := os.Stat(badPid); !os.IsNotExist(err) {
		t.Fatalf("expected malformed pid file to be removed, stat err = %v", err)
	}

	// 3. Dead or non-Kea PID file is removed
	deadPid := filepath.Join(tmpDir, "dead.pid")
	if err := os.WriteFile(deadPid, []byte("999999\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cleanStaleKeaLeasePidFile(deadPid, func(int) bool { return false })
	if _, err := os.Stat(deadPid); !os.IsNotExist(err) {
		t.Fatalf("expected dead/non-kea pid file to be removed, stat err = %v", err)
	}

	// 4. Live Kea PID file is preserved
	livePid := filepath.Join(tmpDir, "live.pid")
	if err := os.WriteFile(livePid, []byte("12345\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cleanStaleKeaLeasePidFile(livePid, func(pid int) bool { return pid == 12345 })
	if _, err := os.Stat(livePid); err != nil {
		t.Fatalf("expected live kea pid file to be preserved, stat err = %v", err)
	}
}

func TestFixSuricataLogrotateAt(t *testing.T) {
	tmpDir := t.TempDir()
	confPath := filepath.Join(tmpDir, "suricata")

	// 1. Rewrites Debian's unguarded /bin/kill -HUP $(cat /var/run/suricata.pid)
	broken := `/var/log/suricata/*.log
/var/log/suricata/*.json
{
	rotate 14
	missingok
	compress
	copytruncate
	sharedscripts
	postrotate
		/bin/kill -HUP $(cat /var/run/suricata.pid)
	endscript
}
`
	if err := os.WriteFile(confPath, []byte(broken), 0644); err != nil {
		t.Fatal(err)
	}
	fixSuricataLogrotateAt(confPath)

	gotRaw, err := os.ReadFile(confPath)
	if err != nil {
		t.Fatal(err)
	}
	got := string(gotRaw)
	wantLine := `[ -s /var/run/suricata.pid ] && /bin/kill -HUP "$(cat /var/run/suricata.pid)" 2>/dev/null || true`
	if got == broken || !strings.Contains(got, wantLine) {
		t.Fatalf("expected hardened postrotate line, got:\n%s", got)
	}

	// 2. Idempotent on second run
	fixSuricataLogrotateAt(confPath)
	gotAgainRaw, err := os.ReadFile(confPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotAgainRaw) != got {
		t.Fatalf("expected idempotent result, got:\n%s", string(gotAgainRaw))
	}

	// 3. Missing file is a harmless no-op
	fixSuricataLogrotateAt(filepath.Join(tmpDir, "nonexistent"))
}
