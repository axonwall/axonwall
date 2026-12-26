package engine

import (
	"context"
	"encoding/binary"
	"log/slog"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	evKey    uint16 = 0x01
	keyPower uint16 = 116
	// 64-bit Linux struct input_event is 24 bytes: sec(8) + usec(8) + type(2) + code(2) + value(4).
	inputEventSize64 = 24
)

// ParseInputEvent decodes a 24-byte Linux input_event record.
func ParseInputEvent(buf []byte) (evType, evCode uint16, evValue int32, ok bool) {
	if len(buf) < inputEventSize64 {
		return 0, 0, 0, false
	}
	evType = binary.LittleEndian.Uint16(buf[16:18])
	evCode = binary.LittleEndian.Uint16(buf[18:20])
	evValue = int32(binary.LittleEndian.Uint32(buf[20:24]))
	return evType, evCode, evValue, true
}

// SupportsPowerKey parses /sys/class/input/<event>/device/capabilities/key hex words.
func SupportsPowerKey(capHex string) bool {
	words := strings.Fields(strings.TrimSpace(capHex))
	if len(words) == 0 {
		return false
	}
	mask := new(big.Int)
	for i := len(words) - 1; i >= 0; i-- {
		w, ok := new(big.Int).SetString(words[i], 16)
		if !ok {
			return false
		}
		shift := uint((len(words) - 1 - i) * 64)
		w.Lsh(w, shift)
		mask.Or(mask, w)
	}
	return mask.Bit(int(keyPower)) == 1
}

// StartPowerKeyMonitor watches Linux evdev nodes capable of KEY_POWER and calls
// onPress (debounced to 5s) instead of allowing the host to power off.
func StartPowerKeyMonitor(ctx context.Context, onPress func(devicePath string)) {
	entries, err := os.ReadDir("/sys/class/input")
	if err != nil {
		return
	}
	var devs []string
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "event") {
			continue
		}
		capBytes, rErr := os.ReadFile(filepath.Join("/sys/class/input", name, "device", "capabilities", "key"))
		if rErr != nil || !SupportsPowerKey(string(capBytes)) {
			continue
		}
		devs = append(devs, filepath.Join("/dev/input", name))
	}
	if len(devs) == 0 {
		slog.Debug("No ACPI KEY_POWER evdev devices detected")
		return
	}
	slog.Info("Power-button capture active (power-off suppressed)", "devices", devs)

	var mu sync.Mutex
	var lastPress time.Time
	notify := func(dev string) {
		mu.Lock()
		if time.Since(lastPress) < 5*time.Second {
			mu.Unlock()
			return
		}
		lastPress = time.Now()
		mu.Unlock()
		if onPress != nil {
			onPress(dev)
		}
	}

	for _, dev := range devs {
		go watchPowerDevice(ctx, dev, notify)
	}
}

func watchPowerDevice(ctx context.Context, dev string, notify func(string)) {
	f, err := os.OpenFile(dev, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		slog.Debug("Cannot open power-key evdev device", "device", dev, "error", err)
		return
	}
	defer f.Close()

	buf := make([]byte, inputEventSize64*8)
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			n, rErr := f.Read(buf)
			if rErr != nil || n < inputEventSize64 {
				continue
			}
			for off := 0; off+inputEventSize64 <= n; off += inputEventSize64 {
				evType, evCode, evVal, ok := ParseInputEvent(buf[off:])
				if ok && evType == evKey && evCode == keyPower && evVal == 1 {
					notify(dev)
				}
			}
		}
	}
}
