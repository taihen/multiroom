package tsparse

// mpegCRC32 computes the MPEG-2 systems CRC-32 over a complete PSI section
// (ISO/IEC 13818-1 Annex B): polynomial 0x04C11DB7, initial value 0xFFFFFFFF,
// MSB-first, with no final inversion. Running it over an intact section
// including the trailing 4 CRC_32 bytes yields 0.
func mpegCRC32(b []byte) uint32 {
	crc := uint32(0xFFFFFFFF)
	for _, x := range b {
		crc ^= uint32(x) << 24
		for range 8 {
			if crc&0x80000000 != 0 {
				crc = (crc << 1) ^ 0x04C11DB7
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}
