package tsparse

import "time"

const nullPID = 0x1FFF

// Parser holds per-stream parse state. Feed and Tick are called only by the
// owning reader goroutine; they update the atomic Stats so the collector can
// read concurrently. tableTimeout governs PAT/PMT staleness detection.
type Parser struct {
	stats        *Stats
	tableTimeout time.Duration

	lastCC map[uint16]uint8 // pid -> last continuity_counter seen with payload
	ccInit map[uint16]bool

	rtpInit bool
	lastSeq uint16

	jitterInit bool
	prevArr    time.Time
	prevTS     uint32
	jitter     float64 // RFC 3550 interarrival jitter, seconds

	lastPAT time.Time
	patSeen bool
	pmtPIDs map[uint16]bool
	lastPMT map[uint16]time.Time

	lastTickBytes uint64
	lastTickTime  time.Time
}

// NewParser returns a parser writing into st.
func NewParser(st *Stats, tableTimeout time.Duration) *Parser {
	return &Parser{
		stats:        st,
		tableTimeout: tableTimeout,
		lastCC:       make(map[uint16]uint8),
		ccInit:       make(map[uint16]bool),
		pmtPIDs:      make(map[uint16]bool),
		lastPMT:      make(map[uint16]time.Time),
	}
}

// Feed processes one datagram observed at time now.
func (p *Parser) Feed(now time.Time, dg []byte) {
	p.stats.Datagrams.Add(1)
	p.stats.Bytes.Add(uint64(len(dg)))
	p.stats.SetLastPacketUnixNano(now.UnixNano())

	tr, off, hdr, ok := Detect(dg)
	if !ok {
		p.stats.SyncLoss.Add(1)
		return
	}
	p.stats.SetTransport(tr)
	if tr == TransportRTP {
		p.feedRTP(now, hdr)
	}
	p.walkTS(now, dg[off:])
}

// walkTS iterates 188-byte TS packets, flagging sync loss on misalignment.
func (p *Parser) walkTS(now time.Time, b []byte) {
	for len(b) >= TSPacketSize {
		if b[0] != SyncByte {
			p.stats.SyncLoss.Add(1)
			return // give up on the rest of this datagram; it is unaligned
		}
		p.parsePacket(now, b[:TSPacketSize])
		b = b[TSPacketSize:]
	}
	if len(b) != 0 {
		p.stats.SyncLoss.Add(1)
	}
}

// parsePacket handles one TS packet header.
func (p *Parser) parsePacket(now time.Time, pkt []byte) {
	p.stats.TSPackets.Add(1)

	pid := uint16(pkt[1]&0x1f)<<8 | uint16(pkt[2])
	tsc := (pkt[3] >> 6) & 0x03
	afc := (pkt[3] >> 4) & 0x03
	cc := pkt[3] & 0x0f
	hasPayload := afc == 0x01 || afc == 0x03

	if tsc != 0 {
		p.stats.SetScrambled(true)
	}
	if pid == nullPID {
		return
	}
	p.checkContinuity(pid, cc, hasPayload, afc, pkt)
	p.checkTables(now, pid, pkt)
}

// --- TEMPORARY STUBS: replaced (not appended) in Tasks 5, 6, 7 ---
func (p *Parser) checkContinuity(pid uint16, cc uint8, hasPayload bool, afc uint8, pkt []byte) {}
func (p *Parser) checkTables(now time.Time, pid uint16, pkt []byte)                            {}
func (p *Parser) feedRTP(now time.Time, hdr RTPHeader)                                         {}
