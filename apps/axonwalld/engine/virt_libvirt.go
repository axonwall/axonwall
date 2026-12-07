package engine

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

var (
	virshRunner = func(args ...string) ([]byte, error) {
		full := append([]string{"-c", "qemu:///system"}, args...)
		return exec.Command("virsh", full...).CombinedOutput()
	}
	virshLookPath = exec.LookPath
	libvirtPidDir = "/run/libvirt/qemu"
	kvmAvailable  = func() bool { _, err := os.Stat("/dev/kvm"); return err == nil }
)

func libvirtDomainName(vmid int) string {
	return fmt.Sprintf("axonwall-vm-%d", vmid)
}

func libvirtSerialSocketPath(vmid int) string {
	return filepath.Join(libvirtPidDir, fmt.Sprintf("axonwall-vm-%d.serial.sock", vmid))
}

func libvirtVncSocketPath(vmid int) string {
	return filepath.Join(libvirtPidDir, fmt.Sprintf("axonwall-vm-%d.vnc.sock", vmid))
}

func libvirtQgaSocketPath(vmid int) string {
	return filepath.Join(libvirtPidDir, fmt.Sprintf("axonwall-vm-%d.qga.sock", vmid))
}

func libvirtNvramPath(vmid int) string {
	return fmt.Sprintf("/var/lib/libvirt/qemu/nvram/axonwall-vm-%d_VARS.fd", vmid)
}

func libvirtAvailable() bool {
	if _, err := virshLookPath("virsh"); err != nil {
		return false
	}
	if _, err := virshRunner("version"); err != nil {
		return false
	}
	return true
}

func resolveOvmfPaths(secureBoot bool) (string, string) {
	type ovmfPair struct {
		code    string
		vars    string
		secboot bool
	}
	candidates := []ovmfPair{
		{code: "/usr/share/OVMF/OVMF_CODE_4M.fd", vars: "/usr/share/OVMF/OVMF_VARS_4M.fd", secboot: false},
		{code: "/usr/share/OVMF/OVMF_CODE_4M.secboot.fd", vars: "/usr/share/OVMF/OVMF_VARS_4M.fd", secboot: true},
		{code: "/usr/share/OVMF/x64/OVMF_CODE.4m.fd", vars: "/usr/share/OVMF/x64/OVMF_VARS.4m.fd", secboot: false},
		{code: "/usr/share/OVMF/x64/OVMF_CODE.secboot.4m.fd", vars: "/usr/share/OVMF/x64/OVMF_VARS.4m.fd", secboot: true},
		{code: "/usr/share/edk2/x64/OVMF_CODE.4m.fd", vars: "/usr/share/edk2/x64/OVMF_VARS.4m.fd", secboot: false},
		{code: "/usr/share/edk2/x64/OVMF_CODE.secboot.4m.fd", vars: "/usr/share/edk2/x64/OVMF_VARS.4m.fd", secboot: true},
		{code: "/usr/share/OVMF/OVMF_CODE.fd", vars: "/usr/share/OVMF/OVMF_VARS.fd", secboot: false},
		{code: "/usr/share/edk2/ovmf/OVMF_CODE.fd", vars: "/usr/share/edk2/ovmf/OVMF_VARS.fd", secboot: false},
	}

	// First pass: matching secboot preference on disk
	for _, c := range candidates {
		if c.secboot != secureBoot {
			continue
		}
		if _, err := os.Stat(c.code); err == nil {
			return c.code, c.vars
		}
	}
	// Second pass: any existing OVMF binary on disk
	for _, c := range candidates {
		if _, err := os.Stat(c.code); err == nil {
			return c.code, c.vars
		}
	}
	if secureBoot {
		return "/usr/share/OVMF/OVMF_CODE_4M.secboot.fd", "/usr/share/OVMF/OVMF_VARS_4M.fd"
	}
	return "/usr/share/OVMF/OVMF_CODE_4M.fd", "/usr/share/OVMF/OVMF_VARS_4M.fd"
}

func argsContainFlagOrToken(args []string, substr string) bool {
	for _, a := range args {
		if a == substr || strings.Contains(a, substr) {
			return true
		}
	}
	return false
}

// validateLibvirtSupportedSpec fails closed when a libvirt-runtime spec uses
// features that BuildLibvirtDomainXML does not yet translate into libvirt XML.
func validateLibvirtSupportedSpec(spec CompiledVmSpec) error {
	if spec.VMID == 100 {
		return fmt.Errorf("Hosted Edge VM 100 must remain on native runtime in this phase")
	}
	if len(spec.VirtioFsShares) > 0 || argsContainFlagOrToken(spec.Args, "vhost-user-fs-pci") {
		return fmt.Errorf("feature virtiofs not yet supported on libvirt runtime")
	}
	if len(spec.PciPassthrough) > 0 || argsContainFlagOrToken(spec.Args, "vfio-pci") {
		return fmt.Errorf("feature PCI passthrough not yet supported on libvirt runtime")
	}
	if len(spec.UsbPassthrough) > 0 || argsContainFlagOrToken(spec.Args, "usb-host") {
		return fmt.Errorf("feature USB passthrough not yet supported on libvirt runtime")
	}
	if len(spec.FwCfg) > 0 || len(spec.FwCfgFiles) > 0 || argsContainFlagOrToken(spec.Args, "-fw_cfg") {
		return fmt.Errorf("feature fw_cfg not yet supported on libvirt runtime")
	}
	if spec.CloudInit != nil || argsContainFlagOrToken(spec.Args, "-cidata.iso") {
		return fmt.Errorf("feature cloud-init ISO not yet supported on libvirt runtime")
	}
	return nil
}

type xmlLibvirtDomain struct {
	XMLName  xml.Name           `xml:"domain"`
	Type     string             `xml:"type,attr"`
	Name     string             `xml:"name"`
	Title    string             `xml:"title,omitempty"`
	Metadata *xmlLibvirtMeta    `xml:"metadata,omitempty"`
	Memory   xmlLibvirtMemory   `xml:"memory"`
	VCPU     xmlLibvirtVCPU     `xml:"vcpu"`
	OS       xmlLibvirtOS       `xml:"os"`
	Features *xmlLibvirtFeats   `xml:"features,omitempty"`
	CPU      xmlLibvirtCPU      `xml:"cpu"`
	Devices  xmlLibvirtDevices  `xml:"devices"`
}

type xmlLibvirtMeta struct {
	AxonwallVM xmlAxonwallMetaVM `xml:"https://axonwall.com/xmlns/libvirt/1.0 vm"`
}

type xmlAxonwallMetaVM struct {
	XMLName xml.Name `xml:"https://axonwall.com/xmlns/libvirt/1.0 vm"`
	VMID    int      `xml:"vmid,attr"`
	HA      bool     `xml:"ha,attr,omitempty"`
}

type xmlLibvirtMemory struct {
	Unit  string `xml:"unit,attr"`
	Value int    `xml:",chardata"`
}

type xmlLibvirtVCPU struct {
	Placement string `xml:"placement,attr"`
	Value     int    `xml:",chardata"`
}

type xmlLibvirtOS struct {
	Type   xmlLibvirtOSType  `xml:"type"`
	Loader *xmlLibvirtLoader `xml:"loader,omitempty"`
	Nvram  *xmlLibvirtNvram  `xml:"nvram,omitempty"`
}

type xmlLibvirtOSType struct {
	Arch    string `xml:"arch,attr"`
	Machine string `xml:"machine,attr"`
	Value   string `xml:",chardata"`
}

type xmlLibvirtLoader struct {
	ReadOnly string `xml:"readonly,attr"`
	Type     string `xml:"type,attr"`
	Secure   string `xml:"secure,attr,omitempty"`
	Value    string `xml:",chardata"`
}

type xmlLibvirtNvram struct {
	Template string `xml:"template,attr,omitempty"`
	Value    string `xml:",chardata"`
}

type xmlLibvirtFeats struct {
	ACPI *struct{}        `xml:"acpi,omitempty"`
	APIC *struct{}        `xml:"apic,omitempty"`
	SMM  *xmlLibvirtState `xml:"smm,omitempty"`
}

type xmlLibvirtState struct {
	State string `xml:"state,attr"`
}

type xmlLibvirtCPU struct {
	Mode     string              `xml:"mode,attr"`
	Topology xmlLibvirtTopology  `xml:"topology"`
}

type xmlLibvirtTopology struct {
	Sockets int `xml:"sockets,attr"`
	Dies    int `xml:"dies,attr"`
	Cores   int `xml:"cores,attr"`
	Threads int `xml:"threads,attr"`
}

type xmlLibvirtDevices struct {
	Emulator   string               `xml:"emulator"`
	Disks      []xmlLibvirtDisk     `xml:"disk,omitempty"`
	Interfaces []xmlLibvirtIface    `xml:"interface,omitempty"`
	Serial     *xmlLibvirtSerial    `xml:"serial,omitempty"`
	Console    *xmlLibvirtConsole   `xml:"console,omitempty"`
	Channels   []xmlLibvirtChannel  `xml:"channel,omitempty"`
	Graphics   *xmlLibvirtGraphics  `xml:"graphics,omitempty"`
	TPM        *xmlLibvirtTPM       `xml:"tpm,omitempty"`
	Watchdog   *xmlLibvirtWatchdog  `xml:"watchdog,omitempty"`
}

type xmlLibvirtDisk struct {
	Type     string               `xml:"type,attr"`
	Device   string               `xml:"device,attr"`
	Driver   xmlLibvirtDiskDriver `xml:"driver"`
	Source   xmlLibvirtDiskSource `xml:"source"`
	Target   xmlLibvirtDiskTarget `xml:"target"`
	ReadOnly *struct{}            `xml:"readonly,omitempty"`
}

type xmlLibvirtDiskDriver struct {
	Name    string `xml:"name,attr"`
	Type    string `xml:"type,attr"`
	Cache   string `xml:"cache,attr,omitempty"`
	Discard string `xml:"discard,attr,omitempty"`
}

type xmlLibvirtDiskSource struct {
	Dev  string `xml:"dev,attr,omitempty"`
	File string `xml:"file,attr,omitempty"`
}

type xmlLibvirtDiskTarget struct {
	Dev string `xml:"dev,attr"`
	Bus string `xml:"bus,attr"`
}

type xmlLibvirtIface struct {
	Type   string                `xml:"type,attr"`
	MAC    *xmlLibvirtMac        `xml:"mac,omitempty"`
	Source xmlLibvirtBridgeSrc   `xml:"source"`
	Vlan   *xmlLibvirtVlan       `xml:"vlan,omitempty"`
	Model  *xmlLibvirtModel      `xml:"model,omitempty"`
}

type xmlLibvirtMac struct {
	Address string `xml:"address,attr"`
}

type xmlLibvirtBridgeSrc struct {
	Bridge string `xml:"bridge,attr"`
}

type xmlLibvirtVlan struct {
	Tag xmlLibvirtVlanTag `xml:"tag"`
}

type xmlLibvirtVlanTag struct {
	ID int `xml:"id,attr"`
}

type xmlLibvirtModel struct {
	Type string `xml:"type,attr"`
}

type xmlLibvirtSerial struct {
	Type   string                 `xml:"type,attr"`
	Source xmlLibvirtUnixSource   `xml:"source"`
	Target xmlLibvirtSerialTarget `xml:"target"`
}

type xmlLibvirtSerialTarget struct {
	Type  string                 `xml:"type,attr"`
	Port  string                 `xml:"port,attr"`
	Model *xmlLibvirtSerialModel `xml:"model,omitempty"`
}

type xmlLibvirtSerialModel struct {
	Name string `xml:"name,attr"`
}

type xmlLibvirtConsole struct {
	Type   string                  `xml:"type,attr"`
	Source xmlLibvirtUnixSource    `xml:"source"`
	Target xmlLibvirtConsoleTarget `xml:"target"`
}

type xmlLibvirtConsoleTarget struct {
	Type string `xml:"type,attr"`
	Port string `xml:"port,attr"`
}

type xmlLibvirtChannel struct {
	Type   string                  `xml:"type,attr"`
	Source xmlLibvirtUnixSource    `xml:"source"`
	Target xmlLibvirtChannelTarget `xml:"target"`
}

type xmlLibvirtChannelTarget struct {
	Type string `xml:"type,attr"`
	Name string `xml:"name,attr"`
}

type xmlLibvirtUnixSource struct {
	Mode string `xml:"mode,attr"`
	Path string `xml:"path,attr"`
}

type xmlLibvirtGraphics struct {
	Type   string `xml:"type,attr"`
	Socket string `xml:"socket,attr"`
}

type xmlLibvirtTPM struct {
	Model   string                `xml:"model,attr"`
	Backend xmlLibvirtTPMBackend  `xml:"backend"`
}

type xmlLibvirtTPMBackend struct {
	Type    string `xml:"type,attr"`
	Version string `xml:"version,attr"`
}

type xmlLibvirtWatchdog struct {
	Model  string `xml:"model,attr"`
	Action string `xml:"action,attr"`
}

func inferSpecBios(spec CompiledVmSpec) string {
	b := strings.ToLower(strings.TrimSpace(spec.Bios))
	if b == "ovmf" || b == "seabios" {
		return b
	}
	for _, a := range spec.Args {
		if strings.Contains(a, "OVMF") || strings.Contains(a, "/var/lib/axonwall/nvram/") {
			return "ovmf"
		}
	}
	return "seabios"
}

func inferSpecWatchdog(spec CompiledVmSpec) string {
	w := strings.ToLower(strings.TrimSpace(spec.Watchdog))
	if w == "i6300esb" || w == "ib700" {
		return w
	}
	for _, a := range spec.Args {
		if a == "i6300esb" {
			return "i6300esb"
		}
		if a == "ib700" {
			return "ib700"
		}
	}
	return ""
}

func inferSpecAgent(spec CompiledVmSpec) bool {
	if spec.Agent {
		return true
	}
	for _, a := range spec.Args {
		if strings.Contains(a, "org.qemu.guest_agent.0") {
			return true
		}
	}
	return false
}

func deterministicMacForVMNic(vmid, idx int) string {
	hexVmid := fmt.Sprintf("%04x", vmid&0xffff)
	return fmt.Sprintf("bc:24:11:%s:%s:%02x", hexVmid[0:2], hexVmid[2:4], idx&0xff)
}

func normalizeDiskZvolDevPath(vmid, idx int, d VmDisk, defaultPool string) string {
	zvol := strings.TrimSpace(d.Zvol)
	if zvol == "" {
		zvol = strings.TrimSpace(d.ResolvedZvol)
	}
	if zvol == "" {
		pool := strings.TrimSpace(d.Pool)
		if pool == "" {
			pool = defaultPool
		}
		if pool == "" {
			pool = "tank"
		}
		zvol = fmt.Sprintf("%s/vms/vm-%d-disk-%d", pool, vmid, idx)
	}
	if strings.HasPrefix(zvol, "/dev/zvol/") {
		return zvol
	}
	return "/dev/zvol/" + strings.TrimPrefix(zvol, "/")
}

// BuildLibvirtDomainXML renders an escaped libvirt <domain type='kvm'> XML definition
// directly from CompiledVmSpec using encoding/xml structs.
func BuildLibvirtDomainXML(spec CompiledVmSpec, defaultPool string) (string, error) {
	if spec.VMID < 100 {
		return "", fmt.Errorf("invalid VMID %d for libvirt domain XML", spec.VMID)
	}
	if defaultPool == "" {
		defaultPool = "tank"
	}

	cores := spec.Cores
	if cores <= 0 {
		cores = 2
	}
	sockets := spec.Sockets
	if sockets <= 0 {
		sockets = 1
	}
	totalVcpus := cores * sockets

	memKiB := spec.MemoryMb * 1024
	if memKiB <= 0 {
		memKiB = 2097152
	}

	emulator := spec.Binary
	switch emulator {
	case "", "qemu-system-x86_64", "/usr/bin/qemu-system-x86_64":
		emulator = "/usr/bin/qemu-system-x86_64"
	case "qemu-system-aarch64", "/usr/bin/qemu-system-aarch64":
		emulator = "/usr/bin/qemu-system-aarch64"
	}

	bios := inferSpecBios(spec)
	osCfg := xmlLibvirtOS{
		Type: xmlLibvirtOSType{
			Arch:    "x86_64",
			Machine: "q35",
			Value:   "hvm",
		},
	}
	feats := &xmlLibvirtFeats{
		ACPI: &struct{}{},
		APIC: &struct{}{},
	}
	if bios == "ovmf" && spec.KernelPath == "" {
		codePath, varsTemplate := resolveOvmfPaths(spec.SecureBoot)
		secAttr := "no"
		if spec.SecureBoot {
			secAttr = "yes"
			feats.SMM = &xmlLibvirtState{State: "on"}
		}
		osCfg.Loader = &xmlLibvirtLoader{
			ReadOnly: "yes",
			Type:     "pflash",
			Secure:   secAttr,
			Value:    codePath,
		}
		osCfg.Nvram = &xmlLibvirtNvram{
			Template: varsTemplate,
			Value:    libvirtNvramPath(spec.VMID),
		}
	}

	var disks []xmlLibvirtDisk
	if !spec.Diskless {
		virtioCount := 0
		scsiSataCount := 0
		ideCount := 0
		for idx, d := range spec.Disks {
			bus := strings.ToLower(strings.TrimSpace(d.Bus))
			if bus == "" {
				bus = "virtio"
			}
			cache := strings.ToLower(strings.TrimSpace(d.Cache))
			if cache == "" {
				cache = "none"
			}
			var targetDev string
			targetBus := bus
			switch bus {
			case "ide":
				targetDev = fmt.Sprintf("hd%c", 'a'+(ideCount%26))
				ideCount++
			case "sata", "scsi":
				targetDev = fmt.Sprintf("sd%c", 'a'+(scsiSataCount%26))
				scsiSataCount++
			case "nvme":
				// Libvirt uses scsi/sata/virtio/ide disk targets; map nvme or keep target bus clean
				targetDev = fmt.Sprintf("vd%c", 'a'+(virtioCount%26))
				targetBus = "virtio"
				virtioCount++
			default:
				targetBus = "virtio"
				targetDev = fmt.Sprintf("vd%c", 'a'+(virtioCount%26))
				virtioCount++
			}
			drv := xmlLibvirtDiskDriver{
				Name:  "qemu",
				Type:  "raw",
				Cache: cache,
			}
			if d.Discard {
				drv.Discard = "unmap"
			}
			xd := xmlLibvirtDisk{
				Type:   "block",
				Device: "disk",
				Driver: drv,
				Source: xmlLibvirtDiskSource{
					Dev: normalizeDiskZvolDevPath(spec.VMID, idx, d, defaultPool),
				},
				Target: xmlLibvirtDiskTarget{
					Dev: targetDev,
					Bus: targetBus,
				},
			}
			if d.ReadOnly {
				xd.ReadOnly = &struct{}{}
			}
			disks = append(disks, xd)
		}
	}
	if spec.Iso != "" {
		disks = append(disks, xmlLibvirtDisk{
			Type:   "file",
			Device: "cdrom",
			Driver: xmlLibvirtDiskDriver{Name: "qemu", Type: "raw"},
			Source: xmlLibvirtDiskSource{File: spec.Iso},
			Target: xmlLibvirtDiskTarget{Dev: "hdc", Bus: "ide"},
			ReadOnly: &struct{}{},
		})
	}

	var ifaces []xmlLibvirtIface
	for idx, nic := range spec.Nics {
		bridge := strings.TrimSpace(nic.Bridge)
		if bridge == "" && spec.Bridges != nil && nic.TapName != "" {
			bridge = strings.TrimSpace(spec.Bridges[nic.TapName])
		}
		if bridge == "" {
			bridge = "br0"
		}
		mac := strings.TrimSpace(nic.ResolvedMac)
		if mac == "" {
			mac = strings.TrimSpace(nic.Mac)
		}
		if mac == "" {
			mac = deterministicMacForVMNic(spec.VMID, idx)
		}
		model := strings.TrimSpace(nic.Model)
		if model == "" {
			model = "virtio"
		}
		iface := xmlLibvirtIface{
			Type:   "bridge",
			MAC:    &xmlLibvirtMac{Address: mac},
			Source: xmlLibvirtBridgeSrc{Bridge: bridge},
			Model:  &xmlLibvirtModel{Type: model},
		}
		if nic.VlanTag > 0 {
			iface.Vlan = &xmlLibvirtVlan{Tag: xmlLibvirtVlanTag{ID: nic.VlanTag}}
		}
		ifaces = append(ifaces, iface)
	}

	serialSock := libvirtSerialSocketPath(spec.VMID)
	devices := xmlLibvirtDevices{
		Emulator:   emulator,
		Disks:      disks,
		Interfaces: ifaces,
		Serial: &xmlLibvirtSerial{
			Type:   "unix",
			Source: xmlLibvirtUnixSource{Mode: "bind", Path: serialSock},
			Target: xmlLibvirtSerialTarget{
				Type:  "isa-serial",
				Port:  "0",
				Model: &xmlLibvirtSerialModel{Name: "isa-serial"},
			},
		},
		Console: &xmlLibvirtConsole{
			Type:   "unix",
			Source: xmlLibvirtUnixSource{Mode: "bind", Path: serialSock},
			Target: xmlLibvirtConsoleTarget{Type: "serial", Port: "0"},
		},
		Graphics: &xmlLibvirtGraphics{
			Type:   "vnc",
			Socket: libvirtVncSocketPath(spec.VMID),
		},
	}

	if inferSpecAgent(spec) {
		devices.Channels = append(devices.Channels, xmlLibvirtChannel{
			Type:   "unix",
			Source: xmlLibvirtUnixSource{Mode: "bind", Path: libvirtQgaSocketPath(spec.VMID)},
			Target: xmlLibvirtChannelTarget{Type: "virtio", Name: "org.qemu.guest_agent.0"},
		})
	}
	if spec.Tpm2 {
		devices.TPM = &xmlLibvirtTPM{
			Model: "tpm-crb",
			Backend: xmlLibvirtTPMBackend{
				Type:    "emulator",
				Version: "2.0",
			},
		}
	}
	if wd := inferSpecWatchdog(spec); wd != "" {
		devices.Watchdog = &xmlLibvirtWatchdog{
			Model:  wd,
			Action: "reset",
		}
	}

	domainType := "kvm"
	cpuMode := "host-passthrough"
	if !kvmAvailable() {
		domainType = "qemu"
		cpuMode = "maximum"
	}

	dom := xmlLibvirtDomain{
		Type:  domainType,
		Name:  libvirtDomainName(spec.VMID),
		Title: spec.Name,
		Metadata: &xmlLibvirtMeta{
			AxonwallVM: xmlAxonwallMetaVM{
				VMID: spec.VMID,
			},
		},
		Memory: xmlLibvirtMemory{Unit: "KiB", Value: memKiB},
		VCPU:   xmlLibvirtVCPU{Placement: "static", Value: totalVcpus},
		OS:     osCfg,
		Features: feats,
		CPU: xmlLibvirtCPU{
			Mode: cpuMode,
			Topology: xmlLibvirtTopology{
				Sockets: sockets,
				Dies:    1,
				Cores:   cores,
				Threads: 1,
			},
		},
		Devices: devices,
	}

	var buf bytes.Buffer
	enc := xml.NewEncoder(&buf)
	enc.Indent("", "  ")
	if err := enc.Encode(dom); err != nil {
		return "", err
	}
	buf.WriteByte('\n')
	return buf.String(), nil
}

func provisionLibvirtZvols(spec CompiledVmSpec, defaultPool string, logger func(format string, args ...any)) error {
	if spec.Diskless {
		return nil
	}
	for idx, disk := range spec.Disks {
		pool := disk.Pool
		if pool == "" {
			pool = defaultPool
		}
		if pool == "" {
			pool = "tank"
		}
		if !validZfsPoolName(pool) {
			return fmt.Errorf("invalid ZFS pool name: %s", pool)
		}
		zvolName := strings.TrimPrefix(disk.Zvol, "/dev/zvol/")
		if zvolName == "" {
			zvolName = strings.TrimPrefix(disk.ResolvedZvol, "/dev/zvol/")
		}
		if zvolName == "" {
			zvolName = fmt.Sprintf("%s/vms/vm-%d-disk-%d", pool, spec.VMID, idx)
		}
		if !validZfsPath(zvolName, true) {
			return fmt.Errorf("invalid ZFS zvol path: %s", zvolName)
		}
		devPath := fmt.Sprintf("/dev/zvol/%s", zvolName)
		if _, err := os.Stat(devPath); os.IsNotExist(err) {
			sizeGb := disk.SizeGb
			if sizeGb <= 0 {
				sizeGb = 32
			}
			if logger != nil {
				logger("Provisioning ZVOL disk %s (%d GB)...", zvolName, sizeGb)
			}
			cmd := exec.Command("zfs", "create", "-p", "-V", fmt.Sprintf("%dG", sizeGb),
				"-o", "compression=lz4", "-o", "volblocksize=16k", zvolName)
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("zvol creation failed: %s (%v)", strings.TrimSpace(string(out)), err)
			}
		}
	}
	return nil
}

func libvirtDefineAndStart(spec CompiledVmSpec, defaultPool string, logger func(format string, args ...any)) error {
	if err := validateLibvirtSupportedSpec(spec); err != nil {
		return err
	}
	if err := provisionLibvirtZvols(spec, defaultPool, logger); err != nil {
		return err
	}
	if st, _ := libvirtState(spec.VMID); st == "stopped" {
		_ = os.Remove(libvirtSerialSocketPath(spec.VMID))
		_ = os.Remove(libvirtVncSocketPath(spec.VMID))
		_ = os.Remove(libvirtQgaSocketPath(spec.VMID))
	}
	xmlStr, err := BuildLibvirtDomainXML(spec, defaultPool)
	if err != nil {
		return err
	}

	tmpFile, err := os.CreateTemp("", fmt.Sprintf("axonwall-vm-%d-*.xml", spec.VMID))
	if err != nil {
		return fmt.Errorf("failed to create temp domain XML: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer os.Remove(tmpPath)

	if _, err := tmpFile.WriteString(xmlStr); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("failed to write temp domain XML: %w", err)
	}
	if err := tmpFile.Chmod(0600); err != nil {
		_ = tmpFile.Close()
		return err
	}
	_ = tmpFile.Close()

	if out, err := virshRunner("define", tmpPath); err != nil {
		return fmt.Errorf("virsh define failed: %s (%w)", strings.TrimSpace(string(out)), err)
	}
	domName := libvirtDomainName(spec.VMID)
	if out, err := virshRunner("start", domName); err != nil {
		return fmt.Errorf("virsh start failed: %s (%w)", strings.TrimSpace(string(out)), err)
	}
	return nil
}

func libvirtStop(vmid int, force bool) error {
	domName := libvirtDomainName(vmid)
	if force {
		out, err := virshRunner("destroy", domName)
		if err != nil {
			msg := strings.ToLower(string(out))
			if strings.Contains(msg, "not running") || strings.Contains(msg, "domain not found") || strings.Contains(msg, "failed to get domain") {
				return nil
			}
			return fmt.Errorf("virsh destroy failed: %s (%w)", strings.TrimSpace(string(out)), err)
		}
		return nil
	}

	if out, err := virshRunner("shutdown", domName); err != nil {
		msg := strings.ToLower(string(out))
		if strings.Contains(msg, "not running") || strings.Contains(msg, "domain not found") || strings.Contains(msg, "failed to get domain") {
			return nil
		}
		return fmt.Errorf("virsh shutdown failed: %s (%w)", strings.TrimSpace(string(out)), err)
	}

	for i := 0; i < 20; i++ {
		st, _ := libvirtState(vmid)
		if st == "stopped" {
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}

	out, err := virshRunner("destroy", domName)
	if err != nil {
		msg := strings.ToLower(string(out))
		if strings.Contains(msg, "not running") || strings.Contains(msg, "domain not found") || strings.Contains(msg, "failed to get domain") {
			return nil
		}
		return fmt.Errorf("virsh destroy fallback failed: %s (%w)", strings.TrimSpace(string(out)), err)
	}
	return nil
}

func libvirtReset(vmid int) error {
	out, err := virshRunner("reset", libvirtDomainName(vmid))
	if err != nil {
		return fmt.Errorf("virsh reset failed: %s (%w)", strings.TrimSpace(string(out)), err)
	}
	return nil
}

func libvirtSuspend(vmid int) error {
	out, err := virshRunner("suspend", libvirtDomainName(vmid))
	if err != nil {
		return fmt.Errorf("virsh suspend failed: %s (%w)", strings.TrimSpace(string(out)), err)
	}
	return nil
}

func libvirtResume(vmid int) error {
	out, err := virshRunner("resume", libvirtDomainName(vmid))
	if err != nil {
		return fmt.Errorf("virsh resume failed: %s (%w)", strings.TrimSpace(string(out)), err)
	}
	return nil
}

func parseLibvirtDomState(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "running":
		return "running"
	case "paused":
		return "paused"
	default:
		return "stopped"
	}
}

func libvirtState(vmid int) (status string, pid int) {
	domName := libvirtDomainName(vmid)
	out, err := virshRunner("domstate", domName)
	if err != nil {
		return "stopped", 0
	}
	st := parseLibvirtDomState(string(out))
	if st == "running" || st == "paused" {
		pidBytes, readErr := os.ReadFile(filepath.Join(libvirtPidDir, domName+".pid"))
		if readErr == nil {
			if p, parseErr := strconv.Atoi(strings.TrimSpace(string(pidBytes))); parseErr == nil && p > 0 {
				pid = p
			}
		}
	}
	return st, pid
}

func libvirtUndefine(vmid int) error {
	domName := libvirtDomainName(vmid)
	out, err := virshRunner("undefine", domName, "--nvram")
	if err != nil {
		msg := strings.ToLower(string(out))
		if strings.Contains(msg, "not found") || strings.Contains(msg, "failed to get domain") {
			return nil
		}
		// Fallback in case domain has no NVRAM or virsh rejects --nvram without pflash
		out2, err2 := virshRunner("undefine", domName)
		if err2 != nil {
			msg2 := strings.ToLower(string(out2))
			if strings.Contains(msg2, "not found") || strings.Contains(msg2, "failed to get domain") {
				return nil
			}
			return fmt.Errorf("virsh undefine failed: %s (%w)", strings.TrimSpace(string(out2)), err2)
		}
	}
	return nil
}
