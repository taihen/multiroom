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
//
// Both transports are confirmed by a sync byte at the payload offset AND, when a
// second TS packet is present in the datagram, a second sync byte exactly 188
// bytes later. The 188-byte spacing of two 0x47s is a strong frame lock: it
// rejects a datagram that merely happens to begin with 0x47 (raw path) or to
// look like an RTP v2 header (RTP path) before it can mislabel the stream and
// bleed sync_loss across the rest of the datagram.
//
// RTP and raw UDP cannot collide: an RTP v2 header begins 0b10xxxxxx (0x80-0xBF)
// while a raw TS datagram begins 0x47, so the raw-first check never swallows an
// RTP packet.
func Detect(dg []byte) (Transport, int, RTPHeader, bool) {
	// Raw UDP/TS: sync byte at offset 0.
	if len(dg) >= TSPacketSize && dg[0] == SyncByte && secondSyncOK(dg, 0) {
		return TransportUDP, 0, RTPHeader{}, true
	}
	// RTP/MP2T: any version-2 header whose payload (past CSRC list and extension)
	// is TS-aligned. The payload type is intentionally NOT checked against the
	// static MP2T type 33: IPTV head-ends routinely negotiate a dynamic type
	// (96-127) via SDP, which the probe never sees, and the TS-aligned payload is
	// itself the proof of MP2T framing.
	if off, ok := rtpPayloadOffset(dg); ok && len(dg) >= off+TSPacketSize &&
		dg[off] == SyncByte && secondSyncOK(dg, off) {
		hdr := RTPHeader{
			Sequence:  uint16(dg[2])<<8 | uint16(dg[3]),
			Timestamp: uint32(dg[4])<<24 | uint32(dg[5])<<16 | uint32(dg[6])<<8 | uint32(dg[7]),
		}
		return TransportRTP, off, hdr, true
	}
	return TransportUnknown, 0, RTPHeader{}, false
}

// rtpPayloadOffset returns the byte offset of the RTP payload for a version-2
// header, accounting for the CSRC list (CC*4 bytes) and an optional extension
// block (4 + length*4 bytes). It returns false when dg is not a parseable v2
// header. The offset is not bounds-checked against the payload itself; the
// caller verifies a TS packet actually starts there.
func rtpPayloadOffset(dg []byte) (int, bool) {
	if len(dg) < rtpHeaderSize || dg[0]>>6 != 2 {
		return 0, false
	}
	off := rtpHeaderSize + int(dg[0]&0x0f)*4 // 12 + CC*4
	if dg[0]&0x10 != 0 {                     // extension present (X bit)
		if off+4 > len(dg) {
			return 0, false
		}
		extWords := int(dg[off+2])<<8 | int(dg[off+3])
		off += 4 + extWords*4
	}
	return off, true
}

// secondSyncOK confirms the next TS packet's sync byte 188 bytes after off when
// the datagram is long enough to hold it. A single-packet datagram has nothing
// to confirm and passes.
func secondSyncOK(dg []byte, off int) bool {
	second := off + TSPacketSize
	if second >= len(dg) {
		return true
	}
	return dg[second] == SyncByte
}
