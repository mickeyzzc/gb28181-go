package sip

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ghettovoice/gosip/log"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/parser"
	"github.com/mickeyzzc/gb28181-go/manscdp"
	"github.com/mickeyzzc/gb28181-go/platform"
	"github.com/stretchr/testify/require"
)

const (
	testDeviceID = "34020000001320000001"
	testServerID = "34020000002000000001"
)

// freeUDPPort returns a free UDP port for the test server to bind.
func freeUDPPort(t *testing.T) int {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("freeUDPPort: %v", err)
	}
	defer conn.Close()
	return conn.LocalAddr().(*net.UDPAddr).Port
}

// testConfig builds a GB28181 server config bound to a free local port.
func testConfig(t *testing.T) Config {
	t.Helper()
	return Config{
		SIPListen: fmt.Sprintf("127.0.0.1:%d", freeUDPPort(t)),
		ServerID:  "34020000002000000001",
		Realm:     "test-realm",
		Password:  "test-password",
	}
}

// testPortBase hands each test server a disjoint 100-port window. A shared
// fixed range (30000..30100) let one test's not-yet-recycled receiver make
// the NEXT test's session bind fail — cascading failures (#571).
var testPortBase atomic.Int32

// startTestServer starts a Server on the config's address and registers a
// cleanup that stops it.
func startTestServer(t *testing.T, cfg Config) (*Server, *platform.DeviceManager) {
	t.Helper()
	base := int(20000 + 100*testPortBase.Add(1))
	dm := platform.NewDeviceManager(60 * time.Second)
	srv := NewServer(cfg, dm, platform.NewSessionManager(platform.NewPortManager(uint16(base), uint16(base+99)), cfg.ServerID), nil)
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = srv.Stop() })
	return srv, dm
}

// sipClient is a minimal raw-UDP SIP client for exercising the server.
type sipClient struct {
	t    *testing.T
	conn *net.UDPConn
	addr *net.UDPAddr
}

func newSIPClient(t *testing.T, serverAddr string) *sipClient {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("newSIPClient: %v", err)
	}
	addr, err := net.ResolveUDPAddr("udp", serverAddr)
	if err != nil {
		t.Fatalf("newSIPClient: resolve %q: %v", serverAddr, err)
	}
	t.Cleanup(func() { conn.Close() })
	return &sipClient{t: t, conn: conn, addr: addr}
}

// localPort returns the client's bound UDP port, used as the Via sent-by so
// the server routes responses back to this socket.
func (c *sipClient) localPort() int {
	c.t.Helper()
	return c.conn.LocalAddr().(*net.UDPAddr).Port
}

// roundTrip sends a request and returns the first final (>= 200) response,
// skipping provisional responses such as 100 Trying.
func (c *sipClient) roundTrip(req sip.Request) sip.Response {
	c.t.Helper()
	if _, err := c.conn.WriteToUDP([]byte(req.String()), c.addr); err != nil {
		c.t.Fatalf("roundTrip: write: %v", err)
	}
	return c.awaitResponse(req)
}

// awaitResponse blocks for the first final (>= 200) response to req, matched
// by Call-ID. Split out of roundTrip so tests that write a request manually
// (e.g. write-then-observe-hook) can still close the transaction out before
// teardown — an in-flight server transaction at socket close races gosip's
// Terminate vs transportErr (upstream closechan/chansend, CI flake class).
func (c *sipClient) awaitResponse(req sip.Request) sip.Response {
	c.t.Helper()
	callID := ""
	if id, ok := req.CallID(); ok {
		callID = id.String()
	}
	buf := make([]byte, 65535)
	for {
		if err := c.conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
			c.t.Fatalf("awaitResponse: set deadline: %v", err)
		}
		n, _, err := c.conn.ReadFromUDP(buf)
		if err != nil {
			c.t.Fatalf("awaitResponse: read: %v", err)
		}
		msg, err := parser.ParseMessage(buf[:n], log.NewDefaultLogrusLogger())
		if err != nil {
			c.t.Fatalf("awaitResponse: parse response: %v", err)
		}
		// Skip unsolicited server-initiated requests (e.g. the catalog query
		// sent right after a successful REGISTER) — they are not responses.
		res, ok := msg.(sip.Response)
		if !ok {
			continue
		}
		// Match by CallID so late responses to earlier requests are ignored.
		if callID != "" {
			if rc, ok := res.CallID(); !ok || rc.String() != callID {
				continue
			}
		}
		if res.StatusCode() >= 200 {
			return res
		}
	}
}

// buildRequest constructs a SIP request addressed to the server.
func buildRequest(t *testing.T, method sip.RequestMethod, deviceID, serverID, serverAddr string, clientPort int, body string, extra ...sip.Header) sip.Request {
	t.Helper()
	host, portStr, err := net.SplitHostPort(serverAddr)
	if err != nil {
		t.Fatalf("buildRequest: bad server addr %q: %v", serverAddr, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("buildRequest: bad port %q: %v", portStr, err)
	}
	portVal := sip.Port(port)

	from := &sip.Address{
		DisplayName: sip.String{Str: deviceID},
		Uri: &sip.SipUri{
			FUser: sip.String{Str: deviceID},
			FHost: host,
		},
	}
	to := &sip.Address{
		DisplayName: sip.String{Str: serverID},
		Uri: &sip.SipUri{
			FUser: sip.String{Str: serverID},
			FHost: host,
		},
	}
	recipient := &sip.SipUri{
		FUser: sip.String{Str: serverID},
		FHost: host,
		FPort: &portVal,
	}

	rb := sip.NewRequestBuilder()
	rb.SetMethod(method)
	rb.SetFrom(from)
	rb.SetTo(to)
	rb.SetRecipient(recipient)
	rb.SetHost(host)
	clientPortVal := sip.Port(clientPort)
	rb.AddVia(&sip.ViaHop{
		Host:   host,
		Port:   &clientPortVal,
		Params: sip.NewParams().Add("branch", sip.String{Str: sip.GenerateBranch()}),
	})
	cid := sip.CallID(fmt.Sprintf("%d-%s", time.Now().UnixNano(), deviceID))
	rb.SetCallID(&cid)
	rb.SetSeqNo(1)
	mf := sip.MaxForwards(70)
	rb.SetMaxForwards(&mf)
	if body != "" {
		rb.SetBody(body)
		ct := sip.ContentType("Application/MANSCDP+xml")
		rb.SetContentType(&ct)
	}
	for _, h := range extra {
		rb.AddHeader(h)
	}
	req, err := rb.Build()
	if err != nil {
		t.Fatalf("buildRequest: %v", err)
	}
	return req
}

// digestAuth computes the Authorization header for a request given the
// WWW-Authenticate challenge received from the server.
func digestAuth(t *testing.T, challenge *sip.GenericHeader, req sip.Request, password string) *sip.GenericHeader {
	t.Helper()
	auth := sip.AuthFromValue(challenge.Contents)
	from, _ := req.From()
	auth.SetUsername(from.Address.User().String())
	auth.SetMethod(string(req.Method()))
	auth.SetUri(req.Recipient().String())
	auth.SetPassword(password)
	if auth.Qop() == "auth" {
		auth.SetNc("00000001")
		auth.SetCNonce("abcdef")
	}
	auth.SetResponse(auth.CalcResponse())
	return &sip.GenericHeader{HeaderName: "Authorization", Contents: auth.String()}
}

// getChallenge extracts the WWW-Authenticate header from a 401 response.
func getChallenge(t *testing.T, res sip.Response) *sip.GenericHeader {
	t.Helper()
	for _, h := range res.GetHeaders("WWW-Authenticate") {
		if gh, ok := h.(*sip.GenericHeader); ok {
			return gh
		}
	}
	t.Fatalf("no WWW-Authenticate header in response")
	return nil
}

func TestServer_Name(t *testing.T) {
	srv := NewServer(Config{}, platform.NewDeviceManager(time.Minute), platform.NewSessionManager(platform.NewPortManager(30000, 30100), ""), nil)
	if got := srv.Name(); got != "gb28181" {
		t.Fatalf("Name() = %q, want %q", got, "gb28181")
	}
}

func TestServer_StartStop(t *testing.T) {
	cfg := testConfig(t)
	srv, _ := startTestServer(t, cfg)
	if err := srv.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := srv.Stop(); err != nil { // idempotent
		t.Fatalf("second Stop: %v", err)
	}
}

func TestServer_Start_Twice(t *testing.T) {
	cfg := testConfig(t)
	srv, _ := startTestServer(t, cfg)
	if err := srv.Start(context.Background()); err != nil { // idempotent
		t.Fatalf("second Start: %v", err)
	}
}

func TestServer_Register_Flow(t *testing.T) {
	cfg := testConfig(t)
	_, dm := startTestServer(t, cfg)
	client := newSIPClient(t, cfg.SIPListen)

	// First REGISTER without credentials → 401 + challenge.
	req := buildRequest(t, sip.REGISTER, testDeviceID, testServerID, cfg.SIPListen, client.localPort(), "")
	res := client.roundTrip(req)
	if res.StatusCode() != 401 {
		t.Fatalf("first REGISTER status = %d, want 401", res.StatusCode())
	}
	challenge := getChallenge(t, res)

	// Second REGISTER with digest → 200, device registered.
	auth := digestAuth(t, challenge, req, cfg.Password)
	req2 := buildRequest(t, sip.REGISTER, testDeviceID, testServerID, cfg.SIPListen, client.localPort(), "", auth)
	res2 := client.roundTrip(req2)
	if res2.StatusCode() != 200 {
		t.Fatalf("authed REGISTER status = %d, want 200", res2.StatusCode())
	}

	dev, ok := dm.Device(testDeviceID)
	if !ok {
		t.Fatalf("device %s not registered", testDeviceID)
	}
	if dev.Status.Load() != platform.DeviceOnline {
		t.Fatalf("device status = %d, want online", dev.Status.Load())
	}
	dev.Mu.RLock()
	netAddr := dev.NetAddr
	dev.Mu.RUnlock()
	if !strings.Contains(netAddr, "127.0.0.1") {
		t.Fatalf("device NetAddr = %q, want client addr", netAddr)
	}
}

func TestServer_Register_UnallowedDevice(t *testing.T) {
	cfg := testConfig(t)
	cfg.AllowedDeviceIDs = []string{"34020000001320000002"}
	startTestServer(t, cfg)
	client := newSIPClient(t, cfg.SIPListen)

	req := buildRequest(t, sip.REGISTER, testDeviceID, testServerID, cfg.SIPListen, client.localPort(), "")
	res := client.roundTrip(req)
	if res.StatusCode() != 403 {
		t.Fatalf("status = %d, want 403", res.StatusCode())
	}
}

func TestServer_Register_BadDigest(t *testing.T) {
	cfg := testConfig(t)
	startTestServer(t, cfg)
	client := newSIPClient(t, cfg.SIPListen)

	req := buildRequest(t, sip.REGISTER, testDeviceID, testServerID, cfg.SIPListen, client.localPort(), "")
	res := client.roundTrip(req)
	challenge := getChallenge(t, res)

	auth := digestAuth(t, challenge, req, "wrong-password")
	req2 := buildRequest(t, sip.REGISTER, testDeviceID, testServerID, cfg.SIPListen, client.localPort(), "", auth)
	res2 := client.roundTrip(req2)
	if res2.StatusCode() != 403 {
		t.Fatalf("status = %d, want 403", res2.StatusCode())
	}
}

func TestServer_Register_NoPassword(t *testing.T) {
	cfg := testConfig(t)
	cfg.Password = ""
	_, dm := startTestServer(t, cfg)
	client := newSIPClient(t, cfg.SIPListen)

	req := buildRequest(t, sip.REGISTER, testDeviceID, testServerID, cfg.SIPListen, client.localPort(), "")
	res := client.roundTrip(req)
	if res.StatusCode() != 200 {
		t.Fatalf("status = %d, want 200", res.StatusCode())
	}
	if _, ok := dm.Device(testDeviceID); !ok {
		t.Fatalf("device not registered")
	}
}

func TestServer_Register_ExpiresZero(t *testing.T) {
	cfg := testConfig(t)
	_, dm := startTestServer(t, cfg)
	client := newSIPClient(t, cfg.SIPListen)

	// Register.
	req := buildRequest(t, sip.REGISTER, testDeviceID, testServerID, cfg.SIPListen, client.localPort(), "")
	res := client.roundTrip(req)
	challenge := getChallenge(t, res)
	auth := digestAuth(t, challenge, req, cfg.Password)
	req2 := buildRequest(t, sip.REGISTER, testDeviceID, testServerID, cfg.SIPListen, client.localPort(), "", auth)
	if res2 := client.roundTrip(req2); res2.StatusCode() != 200 {
		t.Fatalf("register status = %d, want 200", res2.StatusCode())
	}
	if _, ok := dm.Device(testDeviceID); !ok {
		t.Fatalf("device not registered")
	}

	// Unregister with Expires: 0.
	exp := sip.Expires(0)
	req3 := buildRequest(t, sip.REGISTER, testDeviceID, testServerID, cfg.SIPListen, client.localPort(), "", auth, &exp)
	if res3 := client.roundTrip(req3); res3.StatusCode() != 200 {
		t.Fatalf("unregister status = %d, want 200", res3.StatusCode())
	}
	if _, ok := dm.Device(testDeviceID); ok {
		t.Fatalf("device still registered after Expires: 0")
	}
}

func TestServer_Message_Keepalive(t *testing.T) {
	cfg := testConfig(t)
	_, dm := startTestServer(t, cfg)
	client := newSIPClient(t, cfg.SIPListen)

	// Register the device directly (MESSAGE bodies are not authenticated).
	dm.Register(&platform.Device{ID: testDeviceID, NetAddr: "127.0.0.1:9999"})

	body, err := manscdp.Encode(manscdp.Keepalive{
		CmdType:  manscdp.CmdKeepalive,
		SN:       1,
		DeviceID: testDeviceID,
		Status:   "OK",
	})
	if err != nil {
		t.Fatalf("Encode keepalive: %v", err)
	}

	req := buildRequest(t, sip.MESSAGE, testDeviceID, testServerID, cfg.SIPListen, client.localPort(), string(body))
	res := client.roundTrip(req)
	if res.StatusCode() != 200 {
		t.Fatalf("status = %d, want 200", res.StatusCode())
	}
	dev, ok := dm.Device(testDeviceID)
	if !ok {
		t.Fatalf("device not registered")
	}
	if dev.Status.Load() != platform.DeviceOnline {
		t.Fatalf("device status = %d, want online", dev.Status.Load())
	}
}

func TestServer_Message_Catalog(t *testing.T) {
	cfg := testConfig(t)
	_, dm := startTestServer(t, cfg)
	client := newSIPClient(t, cfg.SIPListen)

	dm.Register(&platform.Device{ID: testDeviceID, NetAddr: "127.0.0.1:9999"})

	body, err := manscdp.Encode(manscdp.Catalog{
		CmdType:  manscdp.CmdCatalog,
		SN:       1,
		DeviceID: testDeviceID,
		SumNum:   2,
		Item: []manscdp.Item{
			{DeviceID: "34020000001320000011", Name: "Front Door", Parental: 0},
			{DeviceID: "34020000001320000012", Name: "Back Yard", Parental: 0},
		},
	})
	if err != nil {
		t.Fatalf("Encode catalog: %v", err)
	}

	req := buildRequest(t, sip.MESSAGE, testDeviceID, testServerID, cfg.SIPListen, client.localPort(), string(body))
	res := client.roundTrip(req)
	if res.StatusCode() != 200 {
		t.Fatalf("status = %d, want 200", res.StatusCode())
	}

	channels := dm.Channels(testDeviceID)
	if len(channels) != 2 {
		t.Fatalf("channels = %d, want 2", len(channels))
	}
	if channels[0].ID != "34020000001320000011" || channels[0].Name != "Front Door" {
		t.Fatalf("channel[0] = %+v", channels[0])
	}
}

func TestServer_Message_DeviceInfo(t *testing.T) {
	cfg := testConfig(t)
	_, dm := startTestServer(t, cfg)
	client := newSIPClient(t, cfg.SIPListen)

	dm.Register(&platform.Device{ID: testDeviceID, NetAddr: "127.0.0.1:9999"})

	body, err := manscdp.Encode(manscdp.DeviceInfo{
		CmdType:      manscdp.CmdDeviceInfo,
		SN:           1,
		DeviceID:     testDeviceID,
		DeviceName:   "Hikvision NVR",
		Manufacturer: "Hikvision",
		Model:        "DS-7608",
		Firmware:     "V4.30",
	})
	if err != nil {
		t.Fatalf("Encode device info: %v", err)
	}

	req := buildRequest(t, sip.MESSAGE, testDeviceID, testServerID, cfg.SIPListen, client.localPort(), string(body))
	res := client.roundTrip(req)
	if res.StatusCode() != 200 {
		t.Fatalf("status = %d, want 200", res.StatusCode())
	}

	dev, ok := dm.Device(testDeviceID)
	if !ok {
		t.Fatalf("device not registered")
	}
	dev.Mu.RLock()
	name, manufacturer, model := dev.Name, dev.Manufacturer, dev.Model
	dev.Mu.RUnlock()
	if name != "Hikvision NVR" || manufacturer != "Hikvision" || model != "DS-7608" {
		t.Fatalf("device metadata = name=%q manufacturer=%q model=%q", name, manufacturer, model)
	}
}

func TestServer_Message_InvalidXML(t *testing.T) {
	cfg := testConfig(t)
	startTestServer(t, cfg)
	client := newSIPClient(t, cfg.SIPListen)

	req := buildRequest(t, sip.MESSAGE, testDeviceID, testServerID, cfg.SIPListen, client.localPort(), "not xml at all")
	res := client.roundTrip(req)
	if res.StatusCode() != 400 {
		t.Fatalf("status = %d, want 400", res.StatusCode())
	}
}

func TestServer_Message_EmptyBody(t *testing.T) {
	cfg := testConfig(t)
	startTestServer(t, cfg)
	client := newSIPClient(t, cfg.SIPListen)

	req := buildRequest(t, sip.MESSAGE, testDeviceID, testServerID, cfg.SIPListen, client.localPort(), "")
	res := client.roundTrip(req)
	if res.StatusCode() != 400 {
		t.Fatalf("status = %d, want 400", res.StatusCode())
	}
}

func TestServer_Invite_NoHook(t *testing.T) {
	cfg := testConfig(t)
	startTestServer(t, cfg)
	client := newSIPClient(t, cfg.SIPListen)

	req := buildRequest(t, sip.INVITE, testDeviceID, "34020000001320000011", cfg.SIPListen, client.localPort(), "")
	res := client.roundTrip(req)
	if res.StatusCode() != 486 {
		t.Fatalf("status = %d, want 486", res.StatusCode())
	}
}

func TestServer_Invite_Hook(t *testing.T) {
	cfg := testConfig(t)
	srv, _ := startTestServer(t, cfg)
	client := newSIPClient(t, cfg.SIPListen)

	got := make(chan [2]string, 1)
	srv.SetInviteHook(func(deviceID, channelID string) {
		got <- [2]string{deviceID, channelID}
	})

	req := buildRequest(t, sip.INVITE, testDeviceID, "34020000001320000011", cfg.SIPListen, client.localPort(), "")
	if _, err := client.conn.WriteToUDP([]byte(req.String()), client.addr); err != nil {
		t.Fatalf("write INVITE: %v", err)
	}
	select {
	case ids := <-got:
		if ids[0] != testDeviceID || ids[1] != "34020000001320000011" {
			t.Fatalf("hook got %v", ids)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("hook not called")
	}
}

func TestServer_Bye_NoHook(t *testing.T) {
	cfg := testConfig(t)
	startTestServer(t, cfg)
	client := newSIPClient(t, cfg.SIPListen)

	req := buildRequest(t, sip.BYE, testDeviceID, "34020000001320000011", cfg.SIPListen, client.localPort(), "")
	res := client.roundTrip(req)
	if res.StatusCode() != 200 {
		t.Fatalf("status = %d, want 200", res.StatusCode())
	}
}

func TestServer_Bye_Hook(t *testing.T) {
	cfg := testConfig(t)
	srv, _ := startTestServer(t, cfg)
	client := newSIPClient(t, cfg.SIPListen)

	got := make(chan [2]string, 1)
	srv.SetByeHook(func(deviceID, channelID string) {
		got <- [2]string{deviceID, channelID}
	})

	req := buildRequest(t, sip.BYE, testDeviceID, "34020000001320000011", cfg.SIPListen, client.localPort(), "")
	if _, err := client.conn.WriteToUDP([]byte(req.String()), client.addr); err != nil {
		t.Fatalf("write BYE: %v", err)
	}
	select {
	case ids := <-got:
		if ids[0] != testDeviceID || ids[1] != "34020000001320000011" {
			t.Fatalf("hook got %v", ids)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("hook not called")
	}

	// Close the BYE transaction out before teardown: the hook observation
	// alone doesn't prove the 200 landed, and an in-flight tx at socket
	// close races gosip's Terminate vs transportErr (CI flake 2026-08-29).
	if res := client.awaitResponse(req); res.StatusCode() != 200 {
		t.Fatalf("status = %d, want 200", res.StatusCode())
	}
}

func TestHostOfAddr(t *testing.T) {
	cases := map[string]string{
		"192.168.63.152:36115": "192.168.63.152",
		"10.0.0.1:5060":        "10.0.0.1",
		"bare-addr":            "bare-addr",
	}
	for in, want := range cases {
		if got := hostOfAddr(in); got != want {
			t.Fatalf("hostOfAddr(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestServer_Register_PortRotationKeepsAddressStable(t *testing.T) {
	// SIP-over-UDP stacks may open a fresh socket per REGISTER. A source-port
	// change alone must NOT be treated as a device address change (which
	// recycles media sessions); only an IP change may.
	cfg := testConfig(t)
	_, dm := startTestServer(t, cfg)

	register := func(client *sipClient) {
		req := buildRequest(t, sip.REGISTER, testDeviceID, testServerID, cfg.SIPListen, client.localPort(), "")
		res := client.roundTrip(req)
		if res.StatusCode() != 401 {
			t.Fatalf("first REGISTER status = %d, want 401", res.StatusCode())
		}
		auth := digestAuth(t, getChallenge(t, res), req, cfg.Password)
		req2 := buildRequest(t, sip.REGISTER, testDeviceID, testServerID, cfg.SIPListen, client.localPort(), "", auth)
		if res2 := client.roundTrip(req2); res2.StatusCode() != 200 {
			t.Fatalf("authed REGISTER status = %d, want 200", res2.StatusCode())
		}
	}

	register(newSIPClient(t, cfg.SIPListen))
	// A second socket — same IP, different source port — re-REGISTERs.
	register(newSIPClient(t, cfg.SIPListen))

	dev, ok := dm.Device(testDeviceID)
	if !ok {
		t.Fatalf("device %s no longer registered after port rotation", testDeviceID)
	}
	dev.Mu.RLock()
	netAddr := dev.NetAddr
	dev.Mu.RUnlock()
	if !strings.Contains(netAddr, "127.0.0.1") {
		t.Fatalf("device NetAddr = %q, want the newest client addr", netAddr)
	}
}

// fakeEnroller stubs CameraEnroller for pseudo-channel lifecycle tests.
// Mutex-guarded: mergeCatalogChannels calls it from spawned goroutines while
// assertions read the recorded calls (-race clean).
type fakeEnroller struct {
	mu           sync.Mutex
	enrolled     []string // "deviceID/channelID"
	archived     []string // "deviceID/channelID"
	retired      []string // "deviceID/channelID" (#177)
	subSet       []string // "deviceID/channelID->subChannelID"
	subPersisted map[string]string
	// invites records every OnGB28181Invite cameraID, in order (the
	// live-session-reuse regression asserts a FRESH invite is surfaced when
	// InviteChannel hits an already-up receiver).
	invites []string
	// pbSink, when non-nil, is returned by NewGB28181PlaybackSink (playback
	// fetch tests).
	pbSink platform.AUWriter
	// naluWriter, when non-nil, is returned by GB28181NALUWriter (live
	// InviteChannel tests).
	naluWriter func(au [][]byte, ptsTicks int64, isIDR bool)
	// audioWriter, when non-nil, is returned by GB28181AudioWriter
	// (audio-only channel tests, #135).
	audioWriter func(codec string, data []byte, cfg []byte, ptsTicks int64, samples int)
}

func (f *fakeEnroller) EnsureGB28181Camera(deviceID, channelID, name, sourceIP string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.enrolled = append(f.enrolled, deviceID+"/"+channelID)
	return nil
}

func (f *fakeEnroller) GB28181CameraIDByChannel(deviceID, channelID string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, e := range f.enrolled {
		if e == deviceID+"/"+channelID {
			return "cam-" + channelID, true
		}
	}
	return "", false
}

func (f *fakeEnroller) GB28181NALUWriter(string) func([][]byte, int64, bool) { return f.naluWriter }
func (f *fakeEnroller) GB28181AudioWriter(string) func(string, []byte, []byte, int64, int) {
	return f.audioWriter
}

func (f *fakeEnroller) OnGB28181Invite(cameraID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.invites = append(f.invites, cameraID)
}

func (f *fakeEnroller) OnGB28181Bye(string) {}

func (f *fakeEnroller) inviteCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.invites)
}

func (f *fakeEnroller) NewGB28181PlaybackSink(string) (platform.AUWriter, error) {
	if f.pbSink != nil {
		return f.pbSink, nil
	}
	return nil, errors.New("not implemented in fake")
}

func (f *fakeEnroller) GB28181PlaybackAudioWriter(string) func(string, []byte, []byte, int64, int) {
	return nil
}
func (f *fakeEnroller) UpdateGB28181DeviceMeta(string, string, string) error { return nil }
func (f *fakeEnroller) ArchiveGB28181Camera(deviceID, channelID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.archived = append(f.archived, deviceID+"/"+channelID)
	return nil
}

func (f *fakeEnroller) archivedContains(entry string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.archived, entry)
}

// RetireGB28181Camera implements the optional CameraRetirer seam (#177).
func (f *fakeEnroller) RetireGB28181Camera(deviceID, channelID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retired = append(f.retired, deviceID+"/"+channelID)
	return nil
}

func (f *fakeEnroller) retiredContains(entry string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.retired, entry)
}

// retiredCount counts retirements for one device (all channels).
func (f *fakeEnroller) retiredCount(deviceID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, e := range f.retired {
		if strings.HasPrefix(e, deviceID+"/") {
			n++
		}
	}
	return n
}

func (f *fakeEnroller) enrolledEmpty() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.enrolled) == 0
}

func (f *fakeEnroller) enrolledContains(entry string) bool {
	return f.enrolledCount(entry) > 0
}

func (f *fakeEnroller) enrolledCount(entry string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, e := range f.enrolled {
		if e == entry {
			n++
		}
	}
	return n
}

func (f *fakeEnroller) archivedEmpty() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.archived) == 0
}

// TestServer_Register_SkipsDeviceSelfWhenCatalogChannelsPersisted (#352):
// after a restart, a device whose catalog channels were persisted must NOT
// get its device-self pseudo-channel (and camera) re-created.
func TestServer_Register_SkipsDeviceSelfWhenCatalogChannelsPersisted(t *testing.T) {
	cfg := testConfig(t)
	db := newFakeDeviceStore()

	dm := platform.NewDeviceManager(60 * time.Second)
	srv := NewServer(cfg, dm, platform.NewSessionManager(platform.NewPortManager(30000, 30100), cfg.ServerID), db)
	require.NoError(t, srv.Start(context.Background()))
	t.Cleanup(func() { _ = srv.Stop() })

	// A catalog channel persisted for this device from before the "restart".
	require.NoError(t, db.UpsertGB28181Channel(context.Background(), GB28181Channel{
		ID: testDeviceID + "1", DeviceID: testDeviceID, Status: "idle", UpdatedAt: time.Now(),
	}))

	fe := &fakeEnroller{}
	srv.SetCameraEnroller(fe)

	client := newSIPClient(t, cfg.SIPListen)
	req := buildRequest(t, sip.REGISTER, testDeviceID, testServerID, cfg.SIPListen, client.localPort(), "")
	res := client.roundTrip(req)
	require.EqualValues(t, 401, res.StatusCode())
	auth := digestAuth(t, getChallenge(t, res), req, cfg.Password)
	req2 := buildRequest(t, sip.REGISTER, testDeviceID, testServerID, cfg.SIPListen, client.localPort(), "", auth)
	res2 := client.roundTrip(req2)
	require.EqualValues(t, 200, res2.StatusCode())

	_, ok := dm.FindChannel(testDeviceID, testDeviceID)
	require.False(t, ok, "device-self pseudo-channel must not be created when catalog channels are persisted")
	require.True(t, fe.enrolledEmpty(), "device-self camera must not be enrolled")
}

// TestRetireDeviceSelfChannel: a catalog with real channels retires the idle
// device-self pseudo-channel and archives its camera (#352).
func TestRetireDeviceSelfChannel(t *testing.T) {
	cfg := testConfig(t)
	srv, dm := startTestServer(t, cfg)
	fe := &fakeEnroller{}
	srv.SetCameraEnroller(fe)

	dm.Register(&platform.Device{ID: testDeviceID, NetAddr: "127.0.0.1:60000"})
	dm.RegisterChannel(testDeviceID, &platform.Channel{ID: testDeviceID, DeviceID: testDeviceID})

	srv.mergeCatalogChannels(testDeviceID, []manscdp.Item{
		{DeviceID: testDeviceID + "1", Name: "Real Channel"},
	}, 1)

	_, ok := dm.FindChannel(testDeviceID, testDeviceID)
	require.False(t, ok, "idle device-self channel must be retired when real channels exist")
	require.True(t, fe.archivedContains(testDeviceID+"/"+testDeviceID), "auto-enrolled device-self camera must be archived")
}

// TestRetireDeviceSelfChannel_KeptWhenStreamingOrListed: the pseudo-channel
// survives when it is actively playing or when the catalog lists the device
// ID itself (single-channel devices whose channel equals the device ID).
func TestRetireDeviceSelfChannel_KeptWhenStreamingOrListed(t *testing.T) {
	cfg := testConfig(t)
	srv, dm := startTestServer(t, cfg)
	fe := &fakeEnroller{}
	srv.SetCameraEnroller(fe)

	// Playing device-self: kept.
	dm.Register(&platform.Device{ID: "dev-a", NetAddr: "127.0.0.1:60001"})
	chA := &platform.Channel{ID: "dev-a", DeviceID: "dev-a"}
	chA.Status.Store(int32(platform.ChannelPlaying))
	dm.RegisterChannel("dev-a", chA)
	srv.mergeCatalogChannels("dev-a", []manscdp.Item{{DeviceID: "dev-a-ch1"}}, 1)
	_, ok := dm.FindChannel("dev-a", "dev-a")
	require.True(t, ok, "playing device-self channel must be kept")

	// Catalog lists the device ID itself: kept.
	dm.Register(&platform.Device{ID: "dev-b", NetAddr: "127.0.0.1:60002"})
	dm.RegisterChannel("dev-b", &platform.Channel{ID: "dev-b", DeviceID: "dev-b"})
	srv.mergeCatalogChannels("dev-b", []manscdp.Item{{DeviceID: "dev-b"}}, 1)
	_, ok = dm.FindChannel("dev-b", "dev-b")
	require.True(t, ok, "device-self listed in catalog must be kept")
	require.True(t, fe.archivedEmpty())
}

// TestRetireDeviceSelfChannel_NoRealChannels: parental-only catalogs (org
// trees) must not retire the device-self channel.
func TestRetireDeviceSelfChannel_NoRealChannels(t *testing.T) {
	cfg := testConfig(t)
	srv, dm := startTestServer(t, cfg)
	srv.SetCameraEnroller(&fakeEnroller{})

	dm.Register(&platform.Device{ID: "dev-c", NetAddr: "127.0.0.1:60003"})
	dm.RegisterChannel("dev-c", &platform.Channel{ID: "dev-c", DeviceID: "dev-c"})
	srv.mergeCatalogChannels("dev-c", []manscdp.Item{{DeviceID: "org-1", Parental: 1}}, 1)
	_, ok := dm.FindChannel("dev-c", "dev-c")
	require.True(t, ok, "parental-only catalog must not retire the device-self channel")
}

// TestMergeCatalog_SelfItemIsPlatformID (#105): a catalog that lists the
// device ID itself ALONGSIDE real video channels treats the self item as a
// platform identifier, not a camera — gateway platforms that (non-compliantly)
// report themselves as a catalog item must not become ghost cameras that can
// never stream. Single-channel devices keep the historic behavior (covered by
// TestRetireDeviceSelfChannel_KeptWhenStreamingOrListed).
func TestMergeCatalog_SelfItemIsPlatformID(t *testing.T) {
	cfg := testConfig(t)
	srv, dm := startTestServer(t, cfg)
	fe := &fakeEnroller{}
	srv.SetCameraEnroller(fe)

	dm.Register(&platform.Device{ID: "dev-d", NetAddr: "127.0.0.1:60004"})
	srv.mergeCatalogChannels("dev-d", []manscdp.Item{
		{DeviceID: "dev-d", Name: ""},
		{DeviceID: "dev-d-ch1", Name: "Real Channel"},
	}, 2)

	require.Eventually(t, func() bool { return fe.enrolledContains("dev-d/dev-d-ch1") },
		2*time.Second, 20*time.Millisecond, "real channel must still be enrolled")
	require.Equal(t, 0, fe.enrolledCount("dev-d/dev-d"),
		"self item listed alongside real channels must not be enrolled")
	_, ok := dm.FindChannel("dev-d", "dev-d")
	require.False(t, ok, "self item must not register as a channel when real channels exist")
}

// TestRetireDeviceSelfChannel_MultiChannelCatalogArchivesGhost (#105): an
// already-enrolled self camera (historic ghost, e.g. from the REGISTER-time
// speculative enroll) is archived when a catalog lists the device ID
// alongside real channels — and later catalog cycles must not rebuild it.
func TestRetireDeviceSelfChannel_MultiChannelCatalogArchivesGhost(t *testing.T) {
	cfg := testConfig(t)
	srv, dm := startTestServer(t, cfg)
	fe := &fakeEnroller{}
	srv.SetCameraEnroller(fe)

	dm.Register(&platform.Device{ID: "dev-e", NetAddr: "127.0.0.1:60005"})
	dm.RegisterChannel("dev-e", &platform.Channel{ID: "dev-e", DeviceID: "dev-e"}) // historic ghost channel
	require.NoError(t, fe.EnsureGB28181Camera("dev-e", "dev-e", "", ""))           // historic ghost camera (seed: enrolled count = 1)

	catalog := []manscdp.Item{{DeviceID: "dev-e"}, {DeviceID: "dev-e-ch1", Name: "Real"}}
	srv.mergeCatalogChannels("dev-e", catalog, len(catalog))

	_, ok := dm.FindChannel("dev-e", "dev-e")
	require.False(t, ok, "idle self channel must retire when real channels exist")
	require.True(t, fe.archivedContains("dev-e/dev-e"), "historic ghost camera must be archived")
	require.Equal(t, 1, fe.enrolledCount("dev-e/dev-e"),
		"self item must not be re-enrolled by the catalog cycle")

	// Next catalog cycle: nothing rebuilds (NVR-side archives stay dead).
	srv.mergeCatalogChannels("dev-e", catalog, len(catalog))
	require.Equal(t, 1, fe.enrolledCount("dev-e/dev-e"), "later catalog cycles must not rebuild the ghost")
	_, ok = dm.FindChannel("dev-e", "dev-e")
	require.False(t, ok)
}

// TestMergeCatalog_RetiresAbsentChannels (#177): a COMPLETE catalog that no
// longer lists a channel retires it — the channel leaves the registry and the
// store, the host is asked to archive its camera, and the channels the device
// still lists keep their session status. Re-listing the channel later enrolls
// it again (no tombstone).
func TestMergeCatalog_RetiresAbsentChannels(t *testing.T) {
	cfg := testConfig(t)
	db := newFakeDeviceStore()
	dm := platform.NewDeviceManager(60 * time.Second)
	srv := NewServer(cfg, dm, platform.NewSessionManager(platform.NewPortManager(30000, 30100), cfg.ServerID), db)
	require.NoError(t, srv.Start(context.Background()))
	t.Cleanup(func() { _ = srv.Stop() })
	fe := &fakeEnroller{}
	srv.SetCameraEnroller(fe)

	dm.Register(&platform.Device{ID: "dev-r", NetAddr: "127.0.0.1:60020"})
	three := []manscdp.Item{
		{DeviceID: "dev-r-ch1", Name: "One"},
		{DeviceID: "dev-r-ch2", Name: "Two"},
		{DeviceID: "dev-r-ch3", Name: "Three"},
	}
	srv.mergeCatalogChannels("dev-r", three, len(three))
	require.Eventually(t, func() bool {
		return fe.enrolledContains("dev-r/dev-r-ch1") &&
			fe.enrolledContains("dev-r/dev-r-ch2") &&
			fe.enrolledContains("dev-r/dev-r-ch3")
	}, 2*time.Second, 20*time.Millisecond, "all three channels enroll cameras")

	// A channel persisted from a previous host run, no longer in the registry:
	// the first complete catalog after a restart must prune it too.
	require.NoError(t, db.UpsertGB28181Channel(context.Background(), GB28181Channel{
		ID: "dev-r-ch4", DeviceID: "dev-r", Status: "idle", UpdatedAt: time.Now(),
	}))

	// ch2 is actively streaming: the refresh must leave its session alone.
	ch2, ok := dm.FindChannel("dev-r", "dev-r-ch2")
	require.True(t, ok)
	ch2.Status.Store(int32(platform.ChannelPlaying))

	srv.mergeCatalogChannels("dev-r", three[:2], 2)

	_, ok = dm.FindChannel("dev-r", "dev-r-ch3")
	require.False(t, ok, "channel absent from a complete catalog must be unregistered")
	require.True(t, fe.retiredContains("dev-r/dev-r-ch3"),
		"the host must be asked to archive the retired channel's camera")
	require.False(t, db.hasChannel("dev-r-ch3"), "the retired channel's store row must be deleted")
	require.False(t, db.hasChannel("dev-r-ch4"), "stored channels the catalog omits must be pruned too")
	require.True(t, fe.retiredContains("dev-r/dev-r-ch4"),
		"a stored dead channel's camera must be archived on the first complete catalog")
	require.True(t, db.hasChannel("dev-r-ch1"))

	ch2, ok = dm.FindChannel("dev-r", "dev-r-ch2")
	require.True(t, ok, "channels still listed survive the refresh")
	require.Equal(t, int32(platform.ChannelPlaying), ch2.Status.Load(),
		"a surviving channel's session status must not be reset")
	require.False(t, fe.retiredContains("dev-r/dev-r-ch2"))

	// A later catalog that lists the channel again re-registers it.
	srv.mergeCatalogChannels("dev-r", three, len(three))
	_, ok = dm.FindChannel("dev-r", "dev-r-ch3")
	require.True(t, ok, "a re-listed channel must be registered again (no tombstone)")
}

// TestMergeCatalog_RetirementSafetyValves (#177): retirement is destructive,
// so a catalog that cannot prove it is the whole list must merge additively:
// paged responses (item count < SumNum), SumNum-less messages, empty catalogs
// and org-tree-only (Parental=1) lists never retire anything.
func TestMergeCatalog_RetirementSafetyValves(t *testing.T) {
	cfg := testConfig(t)
	db := newFakeDeviceStore()
	dm := platform.NewDeviceManager(60 * time.Second)
	srv := NewServer(cfg, dm, platform.NewSessionManager(platform.NewPortManager(30000, 30100), cfg.ServerID), db)
	require.NoError(t, srv.Start(context.Background()))
	t.Cleanup(func() { _ = srv.Stop() })
	fe := &fakeEnroller{}
	srv.SetCameraEnroller(fe)

	cases := []struct {
		name   string
		device string
		items  []manscdp.Item
		sumNum int
	}{
		{"paged", "dev-page", []manscdp.Item{
			{DeviceID: "dev-page-ch1"}, {DeviceID: "dev-page-ch2"},
		}, 3},
		{"sum-num-omitted", "dev-nosum", []manscdp.Item{
			{DeviceID: "dev-nosum-ch1"}, {DeviceID: "dev-nosum-ch2"},
		}, 0},
		{"empty", "dev-empty", nil, 0},
		{"empty-with-sum", "dev-empty-sum", nil, 3},
		{"parental-only", "dev-org", []manscdp.Item{
			{DeviceID: "dev-org-grp", Parental: 1},
		}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dm.Register(&platform.Device{ID: tc.device, NetAddr: "127.0.0.1:60021"})
			full := []manscdp.Item{
				{DeviceID: tc.device + "-ch1"},
				{DeviceID: tc.device + "-ch2"},
				{DeviceID: tc.device + "-ch3"},
			}
			srv.mergeCatalogChannels(tc.device, full, len(full))

			srv.mergeCatalogChannels(tc.device, tc.items, tc.sumNum)

			for _, ch := range full {
				_, ok := dm.FindChannel(tc.device, ch.DeviceID)
				require.True(t, ok, "channel %s must survive a catalog that is not provably complete", ch.DeviceID)
			}
			require.Zero(t, fe.retiredCount(tc.device), "no retirement for a non-complete catalog")
		})
	}
}

// blockingEnroller parks EnsureGB28181Camera for one channel so a test can
// land a retirement mid-enroll (#180), and records host-callback order so the
// re-applied retire/archive can be asserted to run AFTER Ensure returns.
type blockingEnroller struct {
	*fakeEnroller
	target  string // "deviceID/channelID" whose Ensure blocks
	started chan struct{}
	release chan struct{}
	once    sync.Once

	evMu   sync.Mutex
	events []string
}

func newBlockingEnroller(target string) *blockingEnroller {
	return &blockingEnroller{
		fakeEnroller: &fakeEnroller{},
		target:       target,
		started:      make(chan struct{}),
		release:      make(chan struct{}),
	}
}

func (b *blockingEnroller) event(ev string) {
	b.evMu.Lock()
	b.events = append(b.events, ev)
	b.evMu.Unlock()
}

func (b *blockingEnroller) EnsureGB28181Camera(deviceID, channelID, name, sourceIP string) error {
	b.event("ensure-start:" + channelID)
	if deviceID+"/"+channelID == b.target {
		b.once.Do(func() { close(b.started) })
		<-b.release
	}
	err := b.fakeEnroller.EnsureGB28181Camera(deviceID, channelID, name, sourceIP)
	b.event("ensure-end:" + channelID)
	return err
}

func (b *blockingEnroller) ArchiveGB28181Camera(deviceID, channelID string) error {
	b.event("archive:" + channelID)
	return b.fakeEnroller.ArchiveGB28181Camera(deviceID, channelID)
}

func (b *blockingEnroller) RetireGB28181Camera(deviceID, channelID string) error {
	b.event("retire:" + channelID)
	return b.fakeEnroller.RetireGB28181Camera(deviceID, channelID)
}

// eventsFor returns the host-callback events recorded for one channel.
func (b *blockingEnroller) eventsFor(channelID string) []string {
	b.evMu.Lock()
	defer b.evMu.Unlock()
	var out []string
	for _, e := range b.events {
		if strings.HasSuffix(e, ":"+channelID) {
			out = append(out, e)
		}
	}
	return out
}

// TestMergeCatalog_RetirementWinsOverInFlightAutoEnroll (#180): a complete
// catalog that drops a channel must retire it even when that channel's
// EnsureGB28181Camera is still running in the host. The first Retire callback
// finds no camera (the host has not bound it yet), so the library must repeat
// it after Ensure returns — otherwise the late camera survives as a ghost.
func TestMergeCatalog_RetirementWinsOverInFlightAutoEnroll(t *testing.T) {
	cfg := testConfig(t)
	srv, dm := startTestServer(t, cfg)
	be := newBlockingEnroller("dev-mid/dev-mid-ch2")
	srv.SetCameraEnroller(be)

	dm.Register(&platform.Device{ID: "dev-mid", NetAddr: "127.0.0.1:60030"})
	two := []manscdp.Item{
		{DeviceID: "dev-mid-ch1", Name: "One"},
		{DeviceID: "dev-mid-ch2", Name: "Two"},
	}
	srv.mergeCatalogChannels("dev-mid", two, len(two))

	select {
	case <-be.started:
	case <-time.After(2 * time.Second):
		t.Fatal("ch2 auto-enrollment did not start")
	}

	// Complete catalog without ch2: the retirement lands mid-Ensure.
	srv.mergeCatalogChannels("dev-mid", two[:1], 1)
	require.True(t, be.retiredContains("dev-mid/dev-mid-ch2"),
		"the host must be asked to retire the vanished channel immediately")
	require.Equal(t, []string{
		"ensure-start:dev-mid-ch2",
		"retire:dev-mid-ch2",
	}, be.eventsFor("dev-mid-ch2"), "the first retire runs while Ensure is still blocked")

	close(be.release)

	require.Eventually(t, func() bool {
		ev := be.eventsFor("dev-mid-ch2")
		return len(ev) == 4
	}, 2*time.Second, 20*time.Millisecond, "retirement must be re-applied after the late Ensure returns")
	require.Equal(t, []string{
		"ensure-start:dev-mid-ch2",
		"retire:dev-mid-ch2",
		"ensure-end:dev-mid-ch2",
		"retire:dev-mid-ch2",
	}, be.eventsFor("dev-mid-ch2"),
		"the second retire must run after Ensure created the camera")
}

// TestRetireDeviceSelf_ArchiveWinsOverInFlightAutoEnroll (#180): the
// device-self pseudo-channel's camera can be created after the pseudo-channel
// was retired. The archive must be re-applied once the in-flight Ensure
// returns, or the ghost camera respawns on every registration.
func TestRetireDeviceSelf_ArchiveWinsOverInFlightAutoEnroll(t *testing.T) {
	cfg := testConfig(t)
	srv, dm := startTestServer(t, cfg)
	be := newBlockingEnroller("dev-self/dev-self")
	srv.SetCameraEnroller(be)

	dm.Register(&platform.Device{ID: "dev-self", NetAddr: "127.0.0.1:60031"})
	dm.RegisterChannel("dev-self", &platform.Channel{ID: "dev-self", DeviceID: "dev-self"})
	srv.autoEnrollDeviceSelf("dev-self", "127.0.0.1")

	select {
	case <-be.started:
	case <-time.After(2 * time.Second):
		t.Fatal("device-self auto-enrollment did not start")
	}

	// A real catalog supersedes the pseudo-channel while Ensure is blocked.
	srv.mergeCatalogChannels("dev-self", []manscdp.Item{{DeviceID: "dev-self-ch1", Name: "Real"}}, 1)
	require.True(t, be.archivedContains("dev-self/dev-self"),
		"the pseudo-channel camera must be archived immediately")
	require.Equal(t, []string{
		"ensure-start:dev-self",
		"archive:dev-self",
	}, be.eventsFor("dev-self"), "the first archive runs while Ensure is still blocked")

	close(be.release)

	require.Eventually(t, func() bool {
		ev := be.eventsFor("dev-self")
		return len(ev) == 4
	}, 2*time.Second, 20*time.Millisecond, "archive must be re-applied after the late Ensure returns")
	require.Equal(t, []string{
		"ensure-start:dev-self",
		"archive:dev-self",
		"ensure-end:dev-self",
		"archive:dev-self",
	}, be.eventsFor("dev-self"),
		"the second archive must run after Ensure created the camera")
}

func (f *fakeEnroller) GB28181RecordingWanted(deviceID, channelID string) bool { return false }

func (f *fakeEnroller) GB28181SubChannelID(deviceID, channelID string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.subPersisted[deviceID+"/"+channelID]
}

func (f *fakeEnroller) SetGB28181SubChannel(deviceID, channelID, subChannelID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.subSet = append(f.subSet, deviceID+"/"+channelID+"->"+subChannelID)
	return nil
}

func (f *fakeEnroller) subSetEmpty() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.subSet) == 0
}

// TestServer_InviteChannel_DefersWhenRecorderNotRunning: a channel bound to
// a camera whose recorder isn't up yet must NOT be INVITE'd. The media would
// feed an orphan hub nobody consumes while the receiver keeps draining, so no
// watchdog ever recycles the dead-wired session (the boot race where a lower
// platform hammering re-REGISTER gets its catalog-driven INVITE in before
// camera-manager startup finishes).
func TestServer_InviteChannel_DefersWhenRecorderNotRunning(t *testing.T) {
	cfg := testConfig(t)
	srv, dm := startTestServer(t, cfg)

	const chID = "34020000001320000021"
	dm.Register(&platform.Device{ID: testDeviceID, NetAddr: "127.0.0.1:9999"})
	dm.RegisterChannel(testDeviceID, &platform.Channel{DeviceID: testDeviceID, ID: chID})

	// Bound camera (fakeEnroller resolves the binding) but no recorder:
	// GB28181NALUWriter always returns nil.
	fe := &fakeEnroller{}
	_ = fe.EnsureGB28181Camera(testDeviceID, chID, "", "")
	srv.SetCameraEnroller(fe)

	err := srv.InviteChannel(testDeviceID, chID)
	require.ErrorContains(t, err, "not running")
	// Nothing half-open must be left behind.
	require.Nil(t, srv.sessionMgr.GetReceiver(chID))
}

// fakeDeviceStore is an in-memory DeviceStore for tests (the NVR-side test
// used a real sqlite DB; the store seam makes the persistence backend itself
// irrelevant to what is under test — server behavior against a pre-populated
// store).
type fakeDeviceStore struct {
	mu       sync.Mutex
	devices  map[string]GB28181Device
	channels map[string]GB28181Channel
}

func newFakeDeviceStore() *fakeDeviceStore {
	return &fakeDeviceStore{devices: map[string]GB28181Device{}, channels: map[string]GB28181Channel{}}
}

func (f *fakeDeviceStore) UpsertGB28181Device(_ context.Context, d GB28181Device) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	d.Status = "online"
	f.devices[d.ID] = d
	return nil
}

func (f *fakeDeviceStore) UpsertGB28181Channel(_ context.Context, c GB28181Channel) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.channels[c.ID] = c
	return nil
}

func (f *fakeDeviceStore) ListGB28181Devices(_ context.Context) ([]GB28181Device, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]GB28181Device, 0, len(f.devices))
	for _, d := range f.devices {
		out = append(out, d)
	}
	return out, nil
}

func (f *fakeDeviceStore) ListGB28181Channels(_ context.Context, deviceID string) ([]GB28181Channel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []GB28181Channel
	for _, c := range f.channels {
		if c.DeviceID == deviceID {
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *fakeDeviceStore) MarkDeviceOffline(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if d, ok := f.devices[id]; ok {
		d.Status = "offline"
		f.devices[id] = d
	}
	return nil
}

func (f *fakeDeviceStore) BindChannelCamera(_ context.Context, channelID, cameraID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := f.channels[channelID]; ok {
		c.CameraID = cameraID
		f.channels[channelID] = c
	}
	return nil
}

func (f *fakeDeviceStore) DeleteGB28181Device(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.devices, id)
	return nil
}

func (f *fakeDeviceStore) GetGB28181Device(_ context.Context, id string) (*GB28181Device, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if d, ok := f.devices[id]; ok {
		return &d, nil
	}
	return nil, fmt.Errorf("device %q not found", id)
}

func (f *fakeDeviceStore) DeleteGB28181Channel(_ context.Context, channelID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.channels, channelID)
	return nil
}

// hasChannel reports whether the store still holds a channel row.
func (f *fakeDeviceStore) hasChannel(channelID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.channels[channelID]
	return ok
}

// TestServer_Message_UploadSnapShotFinished: the 2022 snapshot completion
// notify (MESSAGE) must publish TopicGB28181SnapshotFinished with the
// SessionID + SnapShotList and answer 200 — hosts close their pending
// snapshot sessions on it.
func TestServer_Message_UploadSnapShotFinished(t *testing.T) {
	cfg := testConfig(t)
	srv, dm := startTestServer(t, cfg)
	client := newSIPClient(t, cfg.SIPListen)

	bus := NewEventBus(8)
	srv.SetEventBus(bus)
	events := make(chan Event, 8)
	if err := bus.Subscribe(TopicGB28181SnapshotFinished, events, 8); err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	dm.Register(&platform.Device{ID: testDeviceID, NetAddr: "127.0.0.1:9999"})

	body, err := manscdp.Encode(manscdp.BuildUploadSnapShotFinished(7, testDeviceID, "sess-1234", []string{"f1", "f2", "f3"}))
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	req := buildRequest(t, sip.MESSAGE, testDeviceID, testServerID, cfg.SIPListen, client.localPort(), string(body))
	if res := client.roundTrip(req); res.StatusCode() != 200 {
		t.Fatalf("status = %d, want 200", res.StatusCode())
	}

	select {
	case ev := <-events:
		fin, ok := ev.Data.(GB28181SnapshotFinishedEvent)
		if !ok {
			t.Fatalf("payload type %T", ev.Data)
		}
		if fin.DeviceID != testDeviceID || fin.SessionID != "sess-1234" || fin.SuccessCount != 3 {
			t.Fatalf("event = %+v", fin)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no snapshot-finished event published")
	}
}

// TestMergeCatalog_PhotoelectricImagingType: the GB/T 28181-2022 光电成像类型
// catalog marking (1 = visible light, 2 = thermal imaging) flows from the
// catalog item onto the Channel, so consumers can label/filter thermal
// channels of dual-spectrum devices without re-parsing MANSCDP.
func TestMergeCatalog_PhotoelectricImagingType(t *testing.T) {
	cfg := testConfig(t)
	srv, dm := startTestServer(t, cfg)
	srv.SetCameraEnroller(&fakeEnroller{})

	dm.Register(&platform.Device{ID: testDeviceID, NetAddr: "127.0.0.1:60010"})
	srv.mergeCatalogChannels(testDeviceID, []manscdp.Item{
		{DeviceID: testDeviceID + "1", Name: "Visible"},
		{DeviceID: testDeviceID + "2", Name: "Thermal", PhotoelectricImagingType: 2},
	}, 2)

	ch1, ok := dm.FindChannel(testDeviceID, testDeviceID+"1")
	require.True(t, ok)
	require.Zero(t, ch1.PhotoelectricImagingType, "unmarked channel = unspecified")
	ch2, ok := dm.FindChannel(testDeviceID, testDeviceID+"2")
	require.True(t, ok)
	require.Equal(t, 2, ch2.PhotoelectricImagingType)
}
