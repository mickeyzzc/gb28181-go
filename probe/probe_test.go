package probe

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"
)

// Test helpers build classic pcap bytes in memory. No capture file is ever
// committed (the repo hygiene gate rejects *.pcap): these fixtures are pure
// protocol bytes, generated per test run.

func ethRTP(srcPort, dstPort uint16, ssrc uint32, seq uint16, ts uint32, extension bool, payload []byte) []byte {
	rtp := make([]byte, 12+len(payload))
	rtp[0] = 0x80
	if extension {
		rtp[0] |= 0x10
	}
	rtp[1] = 96 // PS payload type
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
	var buf bytes.Buffer
	buf.Write([]byte{0xd4, 0xc3, 0xb2, 0xa1}) // little-endian classic pcap
	_ = binary.Write(&buf, binary.LittleEndian, uint16(2))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(4))
	_ = binary.Write(&buf, binary.LittleEndian, int32(0))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(0))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(65535))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(1)) // Ethernet
	for _, dag := range dags {
		_ = binary.Write(&buf, binary.LittleEndian, uint32(1700000000))
		_ = binary.Write(&buf, binary.LittleEndian, uint32(0))
		_ = binary.Write(&buf, binary.LittleEndian, uint32(len(dag)))
		_ = binary.Write(&buf, binary.LittleEndian, uint32(len(dag)))
		buf.Write(dag)
	}
	return buf.Bytes()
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
