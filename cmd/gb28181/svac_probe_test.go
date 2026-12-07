package main

import (
	"bytes"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// captureOut redirects the requested stream for the duration of fn. The CLI
// runners write to os.Stdout/os.Stderr directly, so tests must swap them.
func captureOut(t *testing.T, stderr bool, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	if stderr {
		old := os.Stderr
		os.Stderr = w
		defer func() { os.Stderr = old }()
	} else {
		old := os.Stdout
		os.Stdout = w
		defer func() { os.Stdout = old }()
	}
	fn()
	require.NoError(t, w.Close())
	data, err := io.ReadAll(r)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	return string(data)
}

func emptyPCAP(t *testing.T, path string) {
	t.Helper()
	var buf bytes.Buffer
	buf.Write([]byte{0xd4, 0xc3, 0xb2, 0xa1})
	_ = binary.Write(&buf, binary.LittleEndian, uint16(2))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(4))
	_ = binary.Write(&buf, binary.LittleEndian, int32(0))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(0))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(65535))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(1))
	require.NoError(t, os.WriteFile(path, buf.Bytes(), 0o600))
}

func TestSVACProbeRequiresPCAP(t *testing.T) {
	out := captureOut(t, true, func() { runSVACProbe(nil) })
	require.Contains(t, out, "-pcap is required")
}

func TestSVACProbeReportsReadAndParseErrors(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.pcap")
	out := captureOut(t, true, func() { runSVACProbe([]string{"-pcap", missing}) })
	require.Contains(t, out, "read")

	bad := filepath.Join(t.TempDir(), "bad.pcap")
	require.NoError(t, os.WriteFile(bad, []byte("junk"), 0o600))
	out = captureOut(t, true, func() { runSVACProbe([]string{"-pcap", bad}) })
	require.Contains(t, out, "probe:")
}

func TestSVACProbeTextAndJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "empty.pcap")
	emptyPCAP(t, path)

	out := captureOut(t, false, func() { runSVACProbe([]string{"-pcap", path}) })
	require.Contains(t, out, "Flows: none")
	require.Contains(t, out, "addresses omitted")

	out = captureOut(t, false, func() { runSVACProbe([]string{"-pcap", path, "-json"}) })
	require.Contains(t, out, `"UDPPackets": 0`)
}

func TestSVACProbeHelp(t *testing.T) {
	out := captureOut(t, true, func() { runSVACProbe([]string{"-help"}) })
	require.Contains(t, out, "Usage of svac-probe")
}
