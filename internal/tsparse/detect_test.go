package tsparse

import "testing"

// tsPacket builds one 188-byte TS packet with the given PID, payload flag, and CC.
func tsPacket(pid uint16, hasPayload bool, cc uint8) []byte {
	p := make([]byte, TSPacketSize)
	p[0] = SyncByte
	p[1] = byte(pid>>8) & 0x1f
	p[2] = byte(pid & 0xff)
	afc := byte(0x01) // payload only
	if !hasPayload {
		afc = 0x02 // adaptation only
	}
	p[3] = (afc << 4) | (cc & 0x0f)
	return p
}

// udpDatagram concatenates n TS packets (raw UDP/TS).
func udpDatagram(pkts ...[]byte) []byte {
	var out []byte
	for _, p := range pkts {
		out = append(out, p...)
	}
	return out
}

// rtpDatagram wraps TS packets in a minimal 12-byte RTP/MP2T header.
func rtpDatagram(seq uint16, ts uint32, pkts ...[]byte) []byte {
	return rtpDatagramPT(33, seq, ts, pkts...)
}

// rtpDatagramPT wraps TS packets with an explicit payload type (e.g. a dynamic
// PT in 96..127, as IPTV head-ends often negotiate via SDP).
func rtpDatagramPT(pt uint8, seq uint16, ts uint32, pkts ...[]byte) []byte {
	h := make([]byte, 12)
	h[0] = 0x80      // version 2, no padding/extension, CC=0
	h[1] = pt & 0x7f // payload type, marker 0
	h[2] = byte(seq >> 8)
	h[3] = byte(seq & 0xff)
	h[4] = byte(ts >> 24)
	h[5] = byte(ts >> 16)
	h[6] = byte(ts >> 8)
	h[7] = byte(ts & 0xff)
	return append(h, udpDatagram(pkts...)...)
}

// rtpDatagramCSRC wraps TS packets behind a header carrying cc CSRC identifiers
// (4 bytes each), shifting the payload past the fixed 12-byte offset.
func rtpDatagramCSRC(cc uint8, seq uint16, ts uint32, pkts ...[]byte) []byte {
	dg := rtpDatagram(seq, ts, pkts...)
	dg[0] = 0x80 | (cc & 0x0f) // version 2, CC=cc
	csrc := make([]byte, int(cc)*4)
	out := append([]byte{}, dg[:12]...)
	out = append(out, csrc...)
	return append(out, dg[12:]...)
}

// rtpDatagramExt wraps TS packets behind a header with one extension block of
// extWords 32-bit words, shifting the payload past the fixed 12-byte offset.
func rtpDatagramExt(extWords uint16, seq uint16, ts uint32, pkts ...[]byte) []byte {
	dg := rtpDatagram(seq, ts, pkts...)
	dg[0] = 0x90 // version 2, X=1
	ext := make([]byte, 4+int(extWords)*4)
	ext[2] = byte(extWords >> 8)
	ext[3] = byte(extWords & 0xff)
	out := append([]byte{}, dg[:12]...)
	out = append(out, ext...)
	return append(out, dg[12:]...)
}

func TestDetectRawUDP(t *testing.T) {
	dg := udpDatagram(tsPacket(256, true, 0))
	tr, off, _, ok := Detect(dg)
	if !ok || tr != TransportUDP || off != 0 {
		t.Fatalf("Detect raw = (%v,%d,ok=%v), want (UDP,0,true)", tr, off, ok)
	}
}

func TestDetectRTP(t *testing.T) {
	dg := rtpDatagram(100, 9000, tsPacket(256, true, 0))
	tr, off, hdr, ok := Detect(dg)
	if !ok || tr != TransportRTP || off != 12 {
		t.Fatalf("Detect rtp = (%v,%d,ok=%v), want (RTP,12,true)", tr, off, ok)
	}
	if hdr.Sequence != 100 || hdr.Timestamp != 9000 {
		t.Fatalf("rtp hdr = %+v, want seq=100 ts=9000", hdr)
	}
}

func TestDetectGarbage(t *testing.T) {
	if _, _, _, ok := Detect([]byte{0x00, 0x01, 0x02, 0x03}); ok {
		t.Fatal("garbage datagram should not detect")
	}
}

// IPTV head-ends frequently negotiate a dynamic payload type via SDP rather than
// the static MP2T type 33. The TS-aligned payload still proves RTP/MP2T framing.
func TestDetectRTPDynamicPayloadType(t *testing.T) {
	dg := rtpDatagramPT(96, 100, 9000, tsPacket(256, true, 0), tsPacket(256, true, 1))
	tr, off, hdr, ok := Detect(dg)
	if !ok || tr != TransportRTP || off != 12 {
		t.Fatalf("Detect dynamic-PT rtp = (%v,%d,ok=%v), want (RTP,12,true)", tr, off, ok)
	}
	if hdr.Sequence != 100 || hdr.Timestamp != 9000 {
		t.Fatalf("rtp hdr = %+v, want seq=100 ts=9000", hdr)
	}
}

// A CSRC list shifts the TS payload to 12 + cc*4. Detection must follow it.
func TestDetectRTPWithCSRC(t *testing.T) {
	dg := rtpDatagramCSRC(2, 7, 4500, tsPacket(256, true, 0), tsPacket(256, true, 1))
	tr, off, hdr, ok := Detect(dg)
	if !ok || tr != TransportRTP || off != 12+2*4 {
		t.Fatalf("Detect csrc rtp = (%v,%d,ok=%v), want (RTP,20,true)", tr, off, ok)
	}
	if hdr.Sequence != 7 || hdr.Timestamp != 4500 {
		t.Fatalf("rtp hdr = %+v, want seq=7 ts=4500", hdr)
	}
}

// A header extension shifts the TS payload to 12 + 4 + extWords*4.
func TestDetectRTPWithExtension(t *testing.T) {
	dg := rtpDatagramExt(3, 9, 1234, tsPacket(256, true, 0), tsPacket(256, true, 1))
	tr, off, _, ok := Detect(dg)
	if !ok || tr != TransportRTP || off != 12+4+3*4 {
		t.Fatalf("Detect ext rtp = (%v,%d,ok=%v), want (RTP,28,true)", tr, off, ok)
	}
}

// A datagram that leads with a sync byte but lacks the second sync 188 later is
// not raw TS; the second-sync confirmation rejects it rather than mislabelling
// it udp and then bleeding sync_loss on the rest.
func TestDetectFalseUDPRejectedBySecondSync(t *testing.T) {
	dg := make([]byte, 2*TSPacketSize)
	dg[0] = SyncByte
	dg[TSPacketSize] = 0x00 // no sync where the next TS packet must start
	if tr, _, _, ok := Detect(dg); ok || tr != TransportUnknown {
		t.Fatalf("Detect false-udp = (%v,ok=%v), want (Unknown,false)", tr, ok)
	}
}

// A genuine multi-packet raw-UDP datagram is confirmed by the second sync byte.
func TestDetectRawUDPMultiPacket(t *testing.T) {
	dg := udpDatagram(tsPacket(256, true, 0), tsPacket(256, true, 1))
	tr, off, _, ok := Detect(dg)
	if !ok || tr != TransportUDP || off != 0 {
		t.Fatalf("Detect multi-packet raw = (%v,%d,ok=%v), want (UDP,0,true)", tr, off, ok)
	}
}
