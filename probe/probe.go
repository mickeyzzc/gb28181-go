// Package probe analyzes a classic pcap capture of GB/T 28181 media and
// produces a report that is safe to paste into a public issue: no IP
// addresses, payload bytes, certificates, device identities or credentials
// are retained. It is a diagnostic aid, not a codec — SVAC is passed through
// as an opaque access unit, and codec detection from the PSM is a heuristic.
package probe

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
)

const (
	rtpClockHz = 90000
	// jumpMS mirrors the 5-second "RTP clock jumped" guard used by common
	// NVRs — the signal contributors are usually trying to explain.
	jumpMS = 5000
	maxDAG = 16 << 20
)

// Report is the sanitized capture summary. Deliberately absent: addresses,
// ports-only topology, payload bytes, device IDs, certificates, keys.
type Report struct {
	UDPPackets  int
	RTPPackets  int
	Flows       []Flow
	SDPSecurity bool // SDP carried a=security (GB35114 key negotiation)
	SDPPS       bool // SDP carried a=rtpmap:... PS/90000
	Notes       []string
}

// Flow is one RTP stream, keyed by SSRC and payload type.
type Flow struct {
	SSRC            uint32
	PayloadType     uint8
	Codec           string
	Packets         int
	AUs             int
	MaxStepMS       int64
	RTPJumps        int  // timestamp steps > jumpMS
	ExtensionHeader bool // RTP extension present (may be an RFC 8285 signature)
}

// String renders the shareable report. It never prints addresses or bytes.
func (r *Report) String() string {
	var b strings.Builder
	b.WriteString("gb28181 svac-probe (sanitized; addresses omitted)\n")
	fmt.Fprintf(&b, "UDP packets: %d, RTP packets: %d\n", r.UDPPackets, r.RTPPackets)
	fmt.Fprintf(&b, "SDP: a=security=%s, PS/90000=%s\n", yesNo(r.SDPSecurity), yesNo(r.SDPPS))
	if len(r.Flows) == 0 {
		b.WriteString("Flows: none\n")
	} else {
		b.WriteString("Flows:\n")
		for _, f := range r.Flows {
			fmt.Fprintf(&b, "  ssrc=0x%08x pt=%d codec=%s packets=%d aus=%d max_step=%dms jumps>%ds=%d ext_header=%s\n",
				f.SSRC, f.PayloadType, f.Codec, f.Packets, f.AUs, f.MaxStepMS, jumpMS/1000, f.RTPJumps, yesNo(f.ExtensionHeader))
		}
	}
	for _, n := range r.Notes {
		fmt.Fprintf(&b, "Note: %s\n", n)
	}
	return b.String()
}

func yesNo(v bool) string {
	if v {
		return "yes"
	}
	return "no"
}

type flowKey struct {
	ssrc uint32
	pt   uint8
}

type flowState struct {
	flow   Flow
	lastTS uint32
	haveTS bool
	seen   map[uint32]struct{}
}

// Analyze reads a classic pcap stream (what "tcpdump -w" writes) and returns
// a sanitized summary. pcapng is intentionally rejected with a clear hint.
func Analyze(r io.Reader) (*Report, error) {
	br := bufio.NewReader(r)
	header := make([]byte, 24)
	if _, err := io.ReadFull(br, header[:4]); err != nil {
		return nil, fmt.Errorf("probe: short pcap header: %w", err)
	}
	magic := binary.LittleEndian.Uint32(header[:4])
	if magic == 0x0a0d0d0a {
		return nil, errors.New("probe: pcapng is not supported; use tcpdump -w (classic pcap)")
	}
	if _, err := io.ReadFull(br, header[4:]); err != nil {
		return nil, fmt.Errorf("probe: short pcap header: %w", err)
	}
	var order binary.ByteOrder = binary.LittleEndian
	switch magic {
	case 0xa1b2c3d4, 0xa1b23c4d: // little-endian classic pcap (us / ns)
	case 0xd4c3b2a1, 0x4d3cb2a1: // big-endian classic pcap
		order = binary.BigEndian
	default:
		return nil, fmt.Errorf("probe: unknown pcap magic %#x", magic)
	}
	linkType := order.Uint32(header[20:24])

	rep := &Report{}
	flows := make(map[flowKey]*flowState)
	unsupportedLink := false
	for {
		rec := make([]byte, 16)
		_, err := io.ReadFull(br, rec)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("probe: short packet header: %w", err)
		}
		incl := order.Uint32(rec[8:12])
		if incl > maxDAG {
			return nil, fmt.Errorf("probe: implausible packet length %d", incl)
		}
		dag := make([]byte, incl)
		if _, err := io.ReadFull(br, dag); err != nil {
			return nil, fmt.Errorf("probe: short packet data: %w", err)
		}
		ip, ok := ipPayload(dag, linkType)
		if !ok {
			if !unsupportedLink {
				rep.Notes = append(rep.Notes, "unsupported link type or non-IPv4 datagrams skipped")
				unsupportedLink = true
			}
			continue
		}
		payload, ok := udpPayload(ip)
		if !ok {
			continue
		}
		rep.UDPPackets++
		if bytes.Contains(payload, []byte("a=security:")) {
			rep.SDPSecurity = true
		}
		if bytes.Contains(payload, []byte("a=rtpmap:")) && bytes.Contains(payload, []byte("PS/90000")) {
			rep.SDPPS = true
		}
		observeRTP(payload, rep, flows)
	}

	for _, st := range flows {
		rep.Flows = append(rep.Flows, st.flow)
	}
	sort.Slice(rep.Flows, func(i, j int) bool {
		if rep.Flows[i].SSRC != rep.Flows[j].SSRC {
			return rep.Flows[i].SSRC < rep.Flows[j].SSRC
		}
		return rep.Flows[i].PayloadType < rep.Flows[j].PayloadType
	})
	if len(rep.Flows) == 0 {
		rep.Notes = append(rep.Notes, "no RTP packets found")
	}
	return rep, nil
}

// ipPayload extracts the IPv4 datagram from common link-layer headers.
func ipPayload(dag []byte, linkType uint32) ([]byte, bool) {
	switch linkType {
	case 1: // Ethernet
		if len(dag) < 14 || binary.BigEndian.Uint16(dag[12:14]) != 0x0800 {
			return nil, false
		}
		return dag[14:], true
	case 101: // raw IP
		return dag, true
	case 113: // Linux cooked capture (SLL)
		if len(dag) < 16 || binary.BigEndian.Uint16(dag[14:16]) != 0x0800 {
			return nil, false
		}
		return dag[16:], true
	default:
		return nil, false
	}
}

func udpPayload(ip []byte) ([]byte, bool) {
	if len(ip) < 20 || ip[0]>>4 != 4 || ip[9] != 17 {
		return nil, false
	}
	ihl := int(ip[0]&0x0f) * 4
	if ihl < 20 || len(ip) < ihl+8 {
		return nil, false
	}
	if binary.BigEndian.Uint16(ip[6:8]) != 0 { // only the first fragment is usable
		return nil, false
	}
	total := int(binary.BigEndian.Uint16(ip[2:4]))
	if total < ihl+8 || total > len(ip) {
		total = len(ip)
	}
	return ip[ihl+8 : total], true
}

func observeRTP(payload []byte, rep *Report, flows map[flowKey]*flowState) {
	if len(payload) < 12 || payload[0]>>6 != 2 {
		return
	}
	pt := payload[1] & 0x7f
	ssrc := binary.BigEndian.Uint32(payload[8:12])
	ts := binary.BigEndian.Uint32(payload[4:8])
	key := flowKey{ssrc: ssrc, pt: pt}
	st := flows[key]
	if st == nil {
		st = &flowState{flow: Flow{SSRC: ssrc, PayloadType: pt, Codec: detectCodec(payload[12:])}, seen: make(map[uint32]struct{})}
		flows[key] = st
	}
	rep.RTPPackets++
	st.flow.Packets++
	if !st.flow.ExtensionHeader && payload[0]&0x10 != 0 {
		st.flow.ExtensionHeader = true
	}
	if _, ok := st.seen[ts]; !ok {
		st.seen[ts] = struct{}{}
		st.flow.AUs++
	}
	if st.haveTS {
		step := int64(ts - st.lastTS)
		if step < 0 || step > 1<<31 {
			step = 0 // backwards / out-of-order: no forward clock jump
		}
		stepMS := step * 1000 / rtpClockHz
		if stepMS > st.flow.MaxStepMS {
			st.flow.MaxStepMS = stepMS
		}
		if stepMS > jumpMS {
			st.flow.RTPJumps++
		}
	}
	st.lastTS = ts
	st.haveTS = true
}

// detectCodec reads the PSM stream-type / ES-ID pairs carried inside the PS
// payload. SVAC video = 0x80 on ES 0xE0, SVAC audio = 0x9B on ES 0xC0,
// H.264 = 0x1B/0xE0, H.265 = 0x24/0xE0 (GB/T 28181-2022 Annex C).
func detectCodec(ps []byte) string {
	switch {
	case bytes.Contains(ps, []byte{0x80, 0xe0}):
		return "svac-video"
	case bytes.Contains(ps, []byte{0x9b, 0xc0}):
		return "svac-audio"
	case bytes.Contains(ps, []byte{0x1b, 0xe0}):
		return "h264"
	case bytes.Contains(ps, []byte{0x24, 0xe0}):
		return "h265"
	default:
		return "unknown"
	}
}

// ParseFile is a convenience wrapper for callers that already have bytes.
func ParseFile(b []byte) (*Report, error) {
	return Analyze(bytes.NewReader(b))
}
