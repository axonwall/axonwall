package main

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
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
}
