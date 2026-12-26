package engine

import (
	"bufio"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// DiskStat summarizes a physical block device discovered via /sys/block.
type DiskStat struct {
	Device     string `json:"device"`
	Model      string `json:"model,omitempty"`
	SizeBytes  uint64 `json:"sizeBytes"`
	Rotational bool   `json:"rotational"`
}

// NicStat summarizes link state and error/drop counters for a network interface.
type NicStat struct {
	Device    string `json:"device"`
	MAC       string `json:"mac,omitempty"`
	OperState string `json:"operState,omitempty"`
	SpeedMbps int    `json:"speedMbps,omitempty"`
	Driver    string `json:"driver,omitempty"`
	RxBytes   uint64 `json:"rxBytes"`
	TxBytes   uint64 `json:"txBytes"`
	RxErrors  uint64 `json:"rxErrors,omitempty"`
	TxErrors  uint64 `json:"txErrors,omitempty"`
	RxDropped uint64 `json:"rxDropped,omitempty"`
	TxDropped uint64 `json:"txDropped,omitempty"`
}

// HardwareStats holds pure-Go host inventory & health metrics.
type HardwareStats struct {
	CpuModel         string     `json:"cpuModel,omitempty"`
	CpuCores         int        `json:"cpuCores,omitempty"`
	MemTotalBytes    uint64     `json:"memTotalBytes,omitempty"`
	MemAvailBytes    uint64     `json:"memAvailBytes,omitempty"`
	CpuTempC         float64    `json:"cpuTempC,omitempty"`
	BoardName        string     `json:"boardName,omitempty"`
	CidataTotalBytes uint64     `json:"cidataTotalBytes,omitempty"`
	CidataFreeBytes  uint64     `json:"cidataFreeBytes,omitempty"`
	Disks            []DiskStat `json:"disks,omitempty"`
	Nics             []NicStat  `json:"nics,omitempty"`
}

// HardwareProbePaths allows deterministic unit testing against fixture trees.
type HardwareProbePaths struct {
	SysBlock   string
	SysNet     string
	SysThermal string
	DmiProduct string
	CpuInfo    string
	MemInfo    string
	CidataDir  string
}

func defaultHardwareProbePaths() HardwareProbePaths {
	return HardwareProbePaths{
		SysBlock:   "/sys/block",
		SysNet:     "/sys/class/net",
		SysThermal: "/sys/class/thermal",
		DmiProduct: "/sys/class/dmi/id/product_name",
		CpuInfo:    "/proc/cpuinfo",
		MemInfo:    "/proc/meminfo",
		CidataDir:  "/mnt/cidata",
	}
}

func isVirtualBlockDev(name string) bool {
	for _, pfx := range []string{"loop", "ram", "dm-", "zram", "sr", "fd", "md"} {
		if strings.HasPrefix(name, pfx) {
			return true
		}
	}
	return false
}

func readTrimmedFile(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// CollectHardwareStats gathers CPU, RAM, thermal, DMI, disk, and NIC metrics.
func CollectHardwareStats() HardwareStats {
	return CollectHardwareStatsFrom(defaultHardwareProbePaths())
}

// CollectHardwareStatsFrom gathers hardware stats using the supplied paths.
func CollectHardwareStatsFrom(p HardwareProbePaths) HardwareStats {
	st := HardwareStats{
		BoardName: readTrimmedFile(p.DmiProduct),
		CpuTempC:  readMaxThermalC(p.SysThermal),
		Disks:     readBlockDisks(p.SysBlock),
		Nics:      readNicStats(p.SysNet),
	}
	st.CpuModel, st.CpuCores = readCpuInfo(p.CpuInfo)
	st.MemTotalBytes, st.MemAvailBytes = readMemBytes(p.MemInfo)
	if p.CidataDir != "" {
		if fi, err := os.Stat(p.CidataDir); err == nil && fi.IsDir() {
			var fs syscall.Statfs_t
			if err := syscall.Statfs(p.CidataDir, &fs); err == nil && fs.Bsize > 0 {
				bs := uint64(fs.Bsize)
				st.CidataTotalBytes = fs.Blocks * bs
				st.CidataFreeBytes = fs.Bavail * bs
			}
		}
	}
	return st
}

func readCpuInfo(path string) (string, int) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0
	}
	defer f.Close()
	var model string
	cores := 0
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "processor") {
			cores++
		} else if model == "" && strings.HasPrefix(line, "model name") {
			if _, val, ok := strings.Cut(line, ":"); ok {
				model = strings.TrimSpace(val)
			}
		}
	}
	return model, cores
}

func readMemBytes(path string) (uint64, uint64) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0
	}
	defer f.Close()
	var totalKB, availKB uint64
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "MemTotal:") {
			if fields := strings.Fields(line); len(fields) >= 2 {
				totalKB, _ = strconv.ParseUint(fields[1], 10, 64)
			}
		} else if strings.HasPrefix(line, "MemAvailable:") {
			if fields := strings.Fields(line); len(fields) >= 2 {
				availKB, _ = strconv.ParseUint(fields[1], 10, 64)
			}
		}
	}
	return totalKB * 1024, availKB * 1024
}

func readMaxThermalC(dir string) float64 {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	var maxC float64
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "thermal_zone") {
			continue
		}
		raw := readTrimmedFile(filepath.Join(dir, e.Name(), "temp"))
		if raw == "" {
			continue
		}
		mv, err := strconv.ParseFloat(raw, 64)
		if err != nil || mv <= 0 || mv > 150000 {
			continue
		}
		c := mv / 1000.0
		if c > maxC {
			maxC = c
		}
	}
	return maxC
}

func readBlockDisks(dir string) []DiskStat {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var disks []DiskStat
	for _, e := range entries {
		name := e.Name()
		if isVirtualBlockDev(name) {
			continue
		}
		base := filepath.Join(dir, name)
		sectors, err := strconv.ParseUint(readTrimmedFile(filepath.Join(base, "size")), 10, 64)
		if err != nil || sectors == 0 {
			continue
		}
		rot := readTrimmedFile(filepath.Join(base, "queue", "rotational")) == "1"
		disks = append(disks, DiskStat{
			Device:     name,
			Model:      readTrimmedFile(filepath.Join(base, "device", "model")),
			SizeBytes:  sectors * 512,
			Rotational: rot,
		})
	}
	return disks
}

func readUintFile(path string) uint64 {
	v, err := strconv.ParseUint(readTrimmedFile(path), 10, 64)
	if err != nil {
		return 0
	}
	return v
}

func readNicStats(dir string) []NicStat {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var nics []NicStat
	for _, e := range entries {
		name := e.Name()
		if name == "lo" {
			continue
		}
		base := filepath.Join(dir, name)
		spd, _ := strconv.Atoi(readTrimmedFile(filepath.Join(base, "speed")))
		if spd < 0 {
			spd = 0
		}
		var driver string
		if target, err := os.Readlink(filepath.Join(base, "device", "driver")); err == nil {
			driver = filepath.Base(target)
		}
		st := filepath.Join(base, "statistics")
		nics = append(nics, NicStat{
			Device:    name,
			MAC:       readTrimmedFile(filepath.Join(base, "address")),
			OperState: readTrimmedFile(filepath.Join(base, "operstate")),
			SpeedMbps: spd,
			Driver:    driver,
			RxBytes:   readUintFile(filepath.Join(st, "rx_bytes")),
			TxBytes:   readUintFile(filepath.Join(st, "tx_bytes")),
			RxErrors:  readUintFile(filepath.Join(st, "rx_errors")),
			TxErrors:  readUintFile(filepath.Join(st, "tx_errors")),
			RxDropped: readUintFile(filepath.Join(st, "rx_dropped")),
			TxDropped: readUintFile(filepath.Join(st, "tx_dropped")),
		})
	}
	return nics
}
