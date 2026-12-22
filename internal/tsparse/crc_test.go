package tsparse

import "testing"

// TestMPEGCRC32CheckValue pins the standard CRC-32/MPEG-2 check value: the CRC
// of the ASCII string "123456789" is 0x0376E6E7.
func TestMPEGCRC32CheckValue(t *testing.T) {
	if got := mpegCRC32([]byte("123456789")); got != 0x0376E6E7 {
		t.Errorf("mpegCRC32(\"123456789\") = %#08x, want 0x0376E6E7", got)
	}
}

// TestMPEGCRC32SelfCheck verifies the residue property: a buffer with its own
// CRC_32 appended (big-endian) re-CRCs to 0, which is how checkTables validates
// sections.
func TestMPEGCRC32SelfCheck(t *testing.T) {
	data := []byte{0x00, 0xB0, 0x0D, 0x00, 0x01, 0xC1, 0x00, 0x00, 0x00, 0x01, 0xE0, 0x20}
	crc := mpegCRC32(data)
	full := append(data, byte(crc>>24), byte(crc>>16), byte(crc>>8), byte(crc))
	if got := mpegCRC32(full); got != 0 {
		t.Errorf("mpegCRC32(data+crc) = %#08x, want 0", got)
	}
}
