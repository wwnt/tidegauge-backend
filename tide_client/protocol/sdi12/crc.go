package sdi12

const sdi12CRCPoly uint16 = 0xA001

// ComputeCRC calculates the 16-bit SDI-12 CRC (polynomial 0xA001, initial value 0)
// per SDI-12 v1.3 §4.4.12 over data starting at the sensor address byte and
// excluding the trailing CRC characters and CRLF.
func ComputeCRC(data []byte) uint16 {
	var crc uint16
	for _, b := range data {
		crc ^= uint16(b)
		for range 8 {
			if crc&1 != 0 {
				crc = (crc >> 1) ^ sdi12CRCPoly
			} else {
				crc >>= 1
			}
		}
	}
	return crc
}

// EncodeCRC encodes a 16-bit SDI-12 CRC into its three 7-bit ASCII bytes per
// SDI-12 v1.3 §4.4.12.
func EncodeCRC(crc uint16) [3]byte {
	return [3]byte{
		byte(0x40 | (crc >> 12)),
		byte(0x40 | ((crc >> 6) & 0x3F)),
		byte(0x40 | (crc & 0x3F)),
	}
}
