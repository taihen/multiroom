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
	h := make([]byte, 12)
	h[0] = 0x80 // version 2, no padding/extension, CC=0
	h[1] = 33   // payload type MP2T, marker 0
	h[2] = byte(seq >> 8)
	h[3] = byte(seq & 0xff)
	h[4] = byte(ts >> 24)
	h[5] = byte(ts >> 16)
	h[6] = byte(ts >> 8)
	h[7] = byte(ts & 0xff)
	return append(h, udpDatagram(pkts...)...)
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
