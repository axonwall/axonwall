package engine

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCollectHardwareStatsFromFixtures(t *testing.T) {
	tmp := t.TempDir()
	mustWrite := func(rel, data string) {
		full := filepath.Join(tmp, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite("cpuinfo", "processor\t: 0\nmodel name\t: Intel(R) Celeron(R) N5105 @ 2.00GHz\nprocessor\t: 1\n")
	mustWrite("meminfo", "MemTotal:       16384000 kB\nMemAvailable:   15000000 kB\n")
	mustWrite("dmi/product_name", "MiniPC-N5105\n")
	mustWrite("thermal/thermal_zone0/temp", "41500\n")
	mustWrite("thermal/thermal_zone1/temp", "46250\n")
	mustWrite("block/nvme0n1/size", "500118192\n")
	mustWrite("block/nvme0n1/device/model", "Samsung SSD 980\n")
	mustWrite("block/nvme0n1/queue/rotational", "0\n")
	mustWrite("block/loop0/size", "1024\n")
	mustWrite("net/lo/address", "00:00:00:00:00:00\n")
	mustWrite("net/eth0/address", "68:1d:ef:31:f4:21\n")
	mustWrite("net/eth0/operstate", "up\n")
	mustWrite("net/eth0/speed", "1000\n")
	mustWrite("net/eth0/statistics/rx_bytes", "12345\n")
	mustWrite("net/eth0/statistics/tx_bytes", "67890\n")
	mustWrite("net/eth0/statistics/rx_errors", "2\n")

	st := CollectHardwareStatsFrom(HardwareProbePaths{
		SysBlock:   filepath.Join(tmp, "block"),
		SysNet:     filepath.Join(tmp, "net"),
		SysThermal: filepath.Join(tmp, "thermal"),
		DmiProduct: filepath.Join(tmp, "dmi/product_name"),
		CpuInfo:    filepath.Join(tmp, "cpuinfo"),
		MemInfo:    filepath.Join(tmp, "meminfo"),
	})

	if st.CpuCores != 2 || st.CpuModel != "Intel(R) Celeron(R) N5105 @ 2.00GHz" {
		t.Fatalf("unexpected CPU info: %+v", st)
	}
	if st.MemTotalBytes != 16384000*1024 || st.MemAvailBytes != 15000000*1024 {
		t.Fatalf("unexpected mem bytes: %+v", st)
	}
	if st.CpuTempC != 46.25 || st.BoardName != "MiniPC-N5105" {
		t.Fatalf("unexpected thermal/board: %+v", st)
	}
	if len(st.Disks) != 1 || st.Disks[0].Device != "nvme0n1" || st.Disks[0].SizeBytes != 500118192*512 {
		t.Fatalf("unexpected disks: %+v", st.Disks)
	}
	if len(st.Nics) != 1 || st.Nics[0].Device != "eth0" || st.Nics[0].SpeedMbps != 1000 || st.Nics[0].RxErrors != 2 {
		t.Fatalf("unexpected nics: %+v", st.Nics)
	}
}
