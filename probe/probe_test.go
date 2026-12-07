package probe

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// Test helpers build classic pcap bytes in memory. No capture file is ever
// committed (the repo hygiene gate rejects *.pcap): these fixtures are pure
// protocol bytes, generated per test run.

func ethRTP(srcPort, dstPort uint16, ssrc uint32, seq uint16, ts uint32, extension bool, payload []byte) []byte {
	return ethRTPPT(srcPort, dstPort, ssrc, 96, seq, ts, extension, payload)
}

func ethRTPPT(srcPort, dstPort uint16, ssrc uint32, pt uint8, seq uint16, ts uint32, extension bool, payload []byte) []byte {
	rtp := make([]byte, 12+len(payload))
	rtp[0] = 0x80
	if extension {
		rtp[0] |= 0x10
	}
	rtp[1] = pt
	binary.BigEndian.PutUint16(rtp[2:4], seq)
	binary.BigEndian.PutUint32(rtp[4:8], ts)
	binary.BigEndian.PutUint32(rtp[8:12], ssrc)
	copy(rtp[12:], payload)
	return ethUDP(srcPort, dstPort, rtp)
}

func ethUDP(srcPort, dstPort uint16, payload []byte) []byte {
	udp := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint16(udp[0:2], srcPort)
	binary.BigEndian.PutUint16(udp[2:4], dstPort)
	binary.BigEndian.PutUint16(udp[4:6], uint16(len(udp)))
	copy(udp[8:], payload)

	ip := make([]byte, 20+len(udp))
	ip[0] = 0x45
	binary.BigEndian.PutUint16(ip[2:4], uint16(len(ip)))
	ip[9] = 17                            // UDP
	copy(ip[12:16], []byte{192, 0, 2, 1}) // documentation-only addresses
	copy(ip[16:20], []byte{192, 0, 2, 2})
	copy(ip[20:], udp)

	eth := make([]byte, 14+len(ip))
	copy(eth[12:14], []byte{0x08, 0x00})
	copy(eth[14:], ip)
	return eth
}

func classicPCAP(dags [][]byte) []byte {
	return pcapWith(binary.LittleEndian, 1, dags)
}

func pcapWith(order binary.ByteOrder, linkType uint32, dags [][]byte) []byte {
	var buf bytes.Buffer
	if order == binary.LittleEndian {
		buf.Write([]byte{0xd4, 0xc3, 0xb2, 0xa1})
	} else {
		buf.Write([]byte{0xa1, 0xb2, 0xc3, 0xd4})
	}
	_ = binary.Write(&buf, order, uint16(2))
	_ = binary.Write(&buf, order, uint16(4))
	_ = binary.Write(&buf, order, int32(0))
	_ = binary.Write(&buf, order, uint32(0))
	_ = binary.Write(&buf, order, uint32(65535))
	_ = binary.Write(&buf, order, linkType)
	for _, dag := range dags {
		_ = binary.Write(&buf, order, uint32(1700000000))
		_ = binary.Write(&buf, order, uint32(0))
		_ = binary.Write(&buf, order, uint32(len(dag)))
		_ = binary.Write(&buf, order, uint32(len(dag)))
		buf.Write(dag)
	}
	return buf.Bytes()
}

func rawIP(dag []byte) []byte { return dag[14:] }

func sll(dag []byte) []byte {
	out := make([]byte, 16, 16+len(dag))
	binary.BigEndian.PutUint16(out[14:16], 0x0800)
	return append(out, dag[14:]...)
}

func fragmentedUDP(dag []byte) []byte {
	ip := append([]byte(nil), dag[14:]...)
	binary.BigEndian.PutUint16(ip[6:8], 1) // MF flag: not the first fragment
	out := append([]byte(nil), dag[:14]...)
	return append(out, ip...)
}

// svacPSM mimics the PSM bytes of a Program Stream declaring SVAC video
// (stream_type 0x80 on ES 0xE0) — the golden pair used by psmux tests.
func svacPSM() []byte {
	return []byte{0x00, 0x00, 0x01, 0xBA, 0x80, 0xE0, 0x01, 0x02}
}

func TestAnalyzeReportIsSanitized(t *testing.T) {
	const ssrc = 0x01000000
	pkts := [][]byte{
		ethRTP(44421, 30001, ssrc, 1, 0, false, svacPSM()),
		ethRTP(44421, 30001, ssrc, 2, 450100, true, svacPSM()), // 5001.1 ms jump
		ethUDP(5060, 5060, []byte("SIP/2.0 200 OK\r\na=security:vkek\r\na=rtpmap:96 PS/90000\r\n")),
	}
	rep, err := Analyze(bytes.NewReader(classicPCAP(pkts)))
	require.NoError(t, err)

	require.Equal(t, 3, rep.UDPPackets)
	require.Equal(t, 2, rep.RTPPackets)
	require.Len(t, rep.Flows, 1)
	f := rep.Flows[0]
	require.Equal(t, uint32(ssrc), f.SSRC)
	require.Equal(t, "svac-video", f.Codec)
	require.Equal(t, 2, f.Packets)
	require.Equal(t, 2, f.AUs)
	require.Equal(t, 1, f.RTPJumps, "a >5 s RTP timestamp step must be counted")
	require.GreaterOrEqual(t, f.MaxStepMS, int64(5000))
	require.True(t, f.ExtensionHeader, "RFC 8285 / security extension header must be reported")
	require.True(t, rep.SDPSecurity)
	require.True(t, rep.SDPPS)

	out := rep.String()
	require.NotContains(t, out, "192.0.2.1", "no source IP in the shareable report")
	require.NotContains(t, out, "192.0.2.2", "no destination IP in the shareable report")
	require.Contains(t, out, "addresses omitted")
}

func TestAnalyzeIgnoresNonRTPUDP(t *testing.T) {
	rep, err := Analyze(bytes.NewReader(classicPCAP([][]byte{ethUDP(5060, 5060, []byte("REGISTER sip:example SIP/2.0\r\n"))})))
	require.NoError(t, err)
	require.Equal(t, 1, rep.UDPPackets)
	require.Zero(t, rep.RTPPackets)
	require.Empty(t, rep.Flows)
}

func TestAnalyzeRejectsPCAPNG(t *testing.T) {
	_, err := Analyze(bytes.NewReader([]byte{0x0a, 0x0d, 0x0d, 0x0a}))
	require.ErrorContains(t, err, "pcapng")
}

func TestAnalyzeLinkTypesAndEndian(t *testing.T) {
	rtp := ethRTP(44421, 30001, 0x03000000, 7, 9000, false, svacPSM())
	cases := []struct {
		name  string
		order binary.ByteOrder
		link  uint32
		dag   []byte
		want  int
		note  bool
	}{
		{"ethernet-le", binary.LittleEndian, 1, rtp, 1, false},
		{"ethernet-be", binary.BigEndian, 1, rtp, 1, false},
		{"raw-ip", binary.LittleEndian, 101, rawIP(rtp), 1, false},
		{"linux-cooked", binary.LittleEndian, 113, sll(rtp), 1, false},
		{"unsupported-link", binary.LittleEndian, 147, rtp, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rep, err := Analyze(bytes.NewReader(pcapWith(tc.order, tc.link, [][]byte{tc.dag})))
			require.NoError(t, err)
			require.Len(t, rep.Flows, tc.want)
			if tc.note {
				require.NotEmpty(t, rep.Notes)
			} else {
				require.Equal(t, "svac-video", rep.Flows[0].Codec)
			}
		})
	}
}

func TestAnalyzeSkipsNonIPv4AndFragments(t *testing.T) {
	arp := make([]byte, 14)
	binary.BigEndian.PutUint16(arp[12:14], 0x0806)
	dags := [][]byte{arp, fragmentedUDP(ethRTP(44421, 30001, 1, 1, 0, false, svacPSM()))}
	rep, err := Analyze(bytes.NewReader(classicPCAP(dags)))
	require.NoError(t, err)
	require.Zero(t, rep.UDPPackets)
	require.Empty(t, rep.Flows)
}

func TestDetectCodecVariants(t *testing.T) {
	for _, tc := range []struct {
		ps   []byte
		want string
	}{
		{[]byte{0x80, 0xe0}, "svac-video"},
		{[]byte{0x9b, 0xc0}, "svac-audio"},
		{[]byte{0x1b, 0xe0}, "h264"},
		{[]byte{0x24, 0xe0}, "h265"},
		{nil, "unknown"},
	} {
		require.Equal(t, tc.want, detectCodec(tc.ps))
	}
}

func TestAnalyzeFlowSortingAndWrap(t *testing.T) {
	dags := [][]byte{
		ethRTP(44421, 30001, 0x02000000, 1, 0xfffffff0, true, svacPSM()),
		ethRTP(44421, 30001, 0x02000000, 2, 0x10, false, svacPSM()), // 32-tick wrap, not a jump
		ethRTP(44421, 30001, 0x01000000, 3, 1000, false, []byte{0x9b, 0xc0}),
		ethRTPPT(60285, 30002, 0x01000000, 98, 4, 2000, false, []byte{0x9b, 0xc0}), // different PT => new flow
	}
	rep, err := Analyze(bytes.NewReader(classicPCAP(dags)))
	require.NoError(t, err)
	require.Len(t, rep.Flows, 3)
	require.Equal(t, uint32(0x01000000), rep.Flows[0].SSRC)
	require.EqualValues(t, 96, rep.Flows[0].PayloadType)
	require.EqualValues(t, 98, rep.Flows[1].PayloadType)
	require.Equal(t, uint32(0x02000000), rep.Flows[2].SSRC)
	for _, f := range rep.Flows {
		require.Zero(t, f.RTPJumps)
		require.Less(t, f.MaxStepMS, int64(jumpMS))
	}
	require.True(t, rep.Flows[2].ExtensionHeader)
	require.False(t, rep.Flows[0].ExtensionHeader)
}

func TestAnalyzeMalformedInputs(t *testing.T) {
	_, err := Analyze(bytes.NewReader([]byte{1, 2, 3}))
	require.ErrorContains(t, err, "short pcap header")

	header := pcapWith(binary.LittleEndian, 1, nil)[:24]
	rec := make([]byte, 16)
	binary.LittleEndian.PutUint32(rec[8:12], maxDAG+1)
	_, err = Analyze(bytes.NewReader(append(append([]byte(nil), header...), rec...)))
	require.ErrorContains(t, err, "implausible packet length")

	truncated := pcapWith(binary.LittleEndian, 1, [][]byte{{1, 2, 3}})
	_, err = Analyze(bytes.NewReader(truncated[:len(truncated)-1]))
	require.ErrorContains(t, err, "short packet data")

	unknown := append([]byte{0x11, 0x22, 0x33, 0x44}, make([]byte, 20)...)
	_, err = Analyze(bytes.NewReader(unknown))
	require.ErrorContains(t, err, "unknown pcap magic")
}

func TestParseFileAndShareableOutput(t *testing.T) {
	rep, err := ParseFile(classicPCAP(nil))
	require.NoError(t, err)
	require.Empty(t, rep.Flows)
	out := rep.String()
	require.Contains(t, out, "Flows: none")
	require.Contains(t, out, "a=security=no")
	require.Contains(t, out, "addresses omitted")

	jsonBytes, err := json.Marshal(rep)
	require.NoError(t, err)
	require.Contains(t, string(jsonBytes), `"UDPPackets":0`)
	require.NotContains(t, string(jsonBytes), "192.0.2")
}

func TestAnalyzeNanosecondMagic(t *testing.T) {
	pcap := pcapWith(binary.LittleEndian, 1, [][]byte{ethRTP(44421, 30001, 0x04000000, 1, 0, false, svacPSM())})
	copy(pcap[:4], []byte{0x4d, 0x3c, 0xb2, 0xa1}) // little-endian pcap with ns timestamps
	rep, err := Analyze(bytes.NewReader(pcap))
	require.NoError(t, err)
	require.Len(t, rep.Flows, 1)
	require.Equal(t, uint32(0x04000000), rep.Flows[0].SSRC)
}
