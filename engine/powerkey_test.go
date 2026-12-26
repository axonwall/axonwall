package engine

import (
	"encoding/binary"
	"testing"
)

func TestParseInputEventAndPowerCap(t *testing.T) {
	buf := make([]byte, inputEventSize64)
	binary.LittleEndian.PutUint16(buf[16:18], evKey)
	binary.LittleEndian.PutUint16(buf[18:20], keyPower)
	binary.LittleEndian.PutUint32(buf[20:24], 1)

	evType, evCode, evVal, ok := ParseInputEvent(buf)
	if !ok || evType != evKey || evCode != keyPower || evVal != 1 {
		t.Fatalf("unexpected parse result: ok=%v type=%d code=%d val=%d", ok, evType, evCode, evVal)
	}
	if _, _, _, ok := ParseInputEvent(buf[:10]); ok {
		t.Fatalf("expected short buffer to return ok=false")
	}
	// Bit 116 => word index 1 (bits 64..127), bit 52 (1<<52 = 0x10000000000000)
	if !SupportsPowerKey("10000000000000 0") {
		t.Fatalf("expected SupportsPowerKey to detect bit 116")
	}
	if SupportsPowerKey("1000 0") {
		t.Fatalf("expected SupportsPowerKey to reject mask without bit 116")
	}
}
