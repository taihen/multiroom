// Package tsparse parses MPEG-TS over raw UDP and RTP at the header level.
// It imports no networking packages: all behaviour is decided from a datagram
// byte slice plus an injected time, so it is fully unit-testable.
package tsparse

const (
	// TSPacketSize is the fixed MPEG-TS packet length.
	TSPacketSize = 188
	// SyncByte begins every TS packet.
	SyncByte = 0x47
	// rtpHeaderSize is the minimum (no CSRC/extension) RTP header length.
	rtpHeaderSize = 12
	// rtpPayloadTypeMP2T is the static RTP payload type for MPEG-2 TS (RFC 3551).
	rtpPayloadTypeMP2T = 33
)

// Transport identifies how TS packets are wrapped on the wire.
type Transport int

// Transport enumeration values.
const (
	TransportUnknown Transport = iota
	TransportUDP
	TransportRTP
)

func (t Transport) String() string {
	switch t {
	case TransportUDP:
		return "udp"
	case TransportRTP:
		return "rtp"
	default:
		return "unknown"
	}
}

// RTPHeader holds the fields we use for loss/jitter accounting.
type RTPHeader struct {
	Sequence  uint16
	Timestamp uint32
}

// Detect classifies a datagram. On success it returns the transport, the byte
// offset where the first TS packet begins, and (for RTP) the parsed header.
func Detect(dg []byte) (Transport, int, RTPHeader, bool) {
	if len(dg) >= TSPacketSize && dg[0] == SyncByte {
		return TransportUDP, 0, RTPHeader{}, true
	}
	if len(dg) >= rtpHeaderSize+TSPacketSize {
		version := dg[0] >> 6
		pt := dg[1] & 0x7f
		// The fixed 12-byte offset assumes no CSRC list or header extension,
		// which is the norm for MPEG-TS over RTP. The dg[rtpHeaderSize]==SyncByte
		// check makes that assumption self-guarding: a packet with CSRC/extension
		// would not have the sync byte at offset 12 and is classified Unknown
		// rather than misaligned.
		if version == 2 && pt == rtpPayloadTypeMP2T && dg[rtpHeaderSize] == SyncByte {
			hdr := RTPHeader{
				Sequence:  uint16(dg[2])<<8 | uint16(dg[3]),
				Timestamp: uint32(dg[4])<<24 | uint32(dg[5])<<16 | uint32(dg[6])<<8 | uint32(dg[7]),
			}
			return TransportRTP, rtpHeaderSize, hdr, true
		}
	}
	return TransportUnknown, 0, RTPHeader{}, false
}
