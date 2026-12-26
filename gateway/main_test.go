package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gateway/relayproto"

	"github.com/hashicorp/yamux"
)

// ---------------------------------------------------------------------
// Test harness: the real gateway code between a fake control plane and
// fake nodes, over real TLS sockets.
// ---------------------------------------------------------------------

const (
	approvedKey = "sk_test_approved"
	pendingKey  = "sk_test_pending"
)

type fakeControlPlane struct {
	mu         sync.Mutex
	keys       map[string]ed25519.PublicKey // node id -> device key
	banned     map[string]bool
	denied     []string
	sessions   map[string]string // session id -> node id
	reported   map[string]int64  // session id -> last reported total
	finalized  map[string]bool
	authorizes int

	credit   int64 // bytes the customer has paid for
	maxLease int64
	refusal  string // refuse every lease with this
	down     bool   // the metering call fails
	reports  int    // successful metering calls
	leases   int    // leases granted
	ttl      int    // lease lifetime in seconds
	released bool
}

func (f *fakeControlPlane) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer test-internal-key" {
		w.WriteHeader(401)
		return
	}
	var req struct {
		NodeID, APIKey, SessionID             string
		NodeIDs                               []string
		Challenge, CertFingerprint, Signature []byte
		GatewayID                             string
		Sessions                              []sessionTotal
		Leases                                []string
		Release                               bool
	}
	json.NewDecoder(r.Body).Decode(&req)
	f.mu.Lock()
	defer f.mu.Unlock()
	keyStatus := map[string]int{approvedKey: 0, pendingKey: 403}
	status, known := keyStatus[req.APIKey]
	if !known {
		status = 401
	}
	reply := func(code int, v any) { w.WriteHeader(code); json.NewEncoder(w).Encode(v) }
	switch r.URL.Path {
	case "/v1/internal/egress-policy":
		reply(200, map[string]any{"denied_domains": append([]string{}, f.denied...)})
	case "/v1/internal/nodes/authenticate":
		// Must stay identical to nodeAuthMessage in control-plane/relay.go.
		msg := append([]byte("bandwidth-node-auth-v1\x00"), req.Challenge...)
		msg = append(append(msg, req.CertFingerprint...), req.NodeID...)
		switch key := f.keys[req.NodeID]; {
		case key == nil || !ed25519.Verify(key, msg, req.Signature):
			w.WriteHeader(401)
		case f.banned[req.NodeID]:
			w.WriteHeader(409)
		default:
			country := ""
			if strings.HasPrefix(req.NodeID, "ng-") {
				country = "NG"
			}
			reply(200, map[string]string{"country": country})
		}
	case "/v1/internal/nodes/heartbeat":
		eligible := []string{}
		for _, id := range req.NodeIDs {
			if !f.banned[id] {
				eligible = append(eligible, id)
			}
		}
		reply(200, map[string]any{"eligible": eligible})
	case "/v1/internal/relay/authorize":
		f.authorizes++
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		reply(200, map[string]string{"enterprise_id": "ent-1"})
	case "/v1/internal/relay/sessions":
		if status == 0 && req.GatewayID == "" {
			status = 402
		}
		if status == 0 && f.banned[req.NodeID] {
			status = 409
		}
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		id := fmt.Sprintf("s%d", len(f.sessions)+1)
		f.sessions[id] = req.NodeID
		reply(201, map[string]string{"session_id": id})
	case "/v1/internal/relay/usage":
		if f.down || req.GatewayID == "" {
			w.WriteHeader(503)
			return
		}
		f.reports++
		for _, s := range req.Sessions {
			f.reported[s.SessionID] = max(f.reported[s.SessionID], s.Bytes)
			f.finalized[s.SessionID] = f.finalized[s.SessionID] || s.Final
		}
		used := int64(0)
		for _, n := range f.reported {
			used += n
		}
		leases := map[string]lease{}
		for _, id := range req.Leases {
			l := lease{ValidSeconds: f.ttl, Refusal: f.refusal}
			if l.Refusal == "" {
				l.RemainingBytes = max(0, min(f.credit-used, f.maxLease))
				l.Full = l.RemainingBytes == f.maxLease
				if l.RemainingBytes == 0 {
					l.Refusal = "no_credit"
				}
			}
			f.leases++
			leases[id] = l
		}
		f.released = f.released || req.Release
		reply(200, map[string]any{"leases": leases})
	default:
		w.WriteHeader(404)
	}
}

func (f *fakeControlPlane) totals() (opened, finalized int, bytes uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, b := range f.reported {
		bytes += uint64(b)
	}
	for _, done := range f.finalized {
		if done {
			finalized++
		}
	}
	return len(f.sessions), finalized, bytes
}

func (f *fakeControlPlane) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

type gatewayUnderTest struct {
	t          *testing.T
	cp         *fakeControlPlane
	reg        *registry
	sessions   *sessionManager
	meter      *meter
	in         *ingress
	tunnelAddr string
	proxyAddr  string
	cert       *x509.Certificate
	pool       *x509.CertPool
	stop       context.CancelFunc
}

func startGateway(t *testing.T, tweak func(*gatewayUnderTest)) *gatewayUnderTest {
	t.Helper()
	fcp := &fakeControlPlane{keys: map[string]ed25519.PublicKey{}, banned: map[string]bool{},
		denied: []string{"denied.example"}, sessions: map[string]string{},
		reported: map[string]int64{}, finalized: map[string]bool{}, credit: 1 << 40, maxLease: 1 << 30, ttl: 300}
	cpSrv := httptest.NewServer(fcp)
	t.Cleanup(cpSrv.Close)

	// httptest's certificate is valid for 127.0.0.1 and example.com.
	certSrv := httptest.NewUnstartedServer(nil)
	certSrv.StartTLS()
	cert, leaf := certSrv.TLS.Certificates[0], certSrv.Certificate()
	certSrv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cp := newControlPlane(cpSrv.URL, "test-internal-key")
	g := &gatewayUnderTest{t: t, cp: fcp, cert: leaf, pool: x509.NewCertPool(), stop: cancel}
	g.pool.AddCert(leaf)
	g.reg = newRegistry(cp, 10)
	g.meter = newMeter(cp, 20*time.Millisecond)
	g.sessions = newSessionManager(cp, g.meter, 50*time.Millisecond, time.Hour, 1<<30)
	g.in = &ingress{cp: cp, reg: g.reg, sessions: g.sessions, meter: g.meter, auth: newAuthCache(cp, time.Minute),
		audit:        slog.New(slog.NewJSONHandler(io.Discard, nil)),
		allowedPorts: map[uint16]bool{80: true, 443: true}, dialTimeout: 2 * time.Second,
		idleTimeout: 5 * time.Second, maxStreamAge: time.Minute, ctx: ctx}
	if tweak != nil {
		tweak(g)
	}
	meterCtx, stopMeter := context.WithCancel(context.Background())
	t.Cleanup(stopMeter)
	go g.meter.run(meterCtx)
	g.reg.refreshPolicy()

	listen := func(min uint16) net.Listener {
		l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: min, NextProtos: []string{"http/1.1"}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { l.Close() })
		return l
	}
	fp := sha256.Sum256(cert.Certificate[0])
	tl := listen(tls.VersionTLS13)
	ts := &tunnelServer{reg: g.reg, certFingerprint: fp[:], handshakeTimeout: time.Second, maxStreamAge: time.Minute}
	go ts.serve(tl)
	pl := listen(tls.VersionTLS12)
	srv := &http.Server{Handler: g.in}
	go srv.Serve(pl)
	t.Cleanup(func() { srv.Close() })
	g.tunnelAddr, g.proxyAddr = tl.Addr().String(), pl.Addr().String()
	return g
}

// fakeNode is a minimal Go node. dial decides what each target becomes.
type fakeNode struct {
	id     string
	key    ed25519.PrivateKey
	dial   func(host string, port uint16) (net.Conn, string)
	dials  atomic.Int32
	sess   *yamux.Session
	ctrl   net.Conn
	policy chan []string
}

func (g *gatewayUnderTest) newNode(id string, dial func(string, uint16) (net.Conn, string)) *fakeNode {
	pub, key, _ := ed25519.GenerateKey(nil)
	g.cp.mu.Lock()
	g.cp.keys[id] = pub
	g.cp.mu.Unlock()
	return &fakeNode{id: id, key: key, dial: dial, policy: make(chan []string, 10)}
}

func (g *gatewayUnderTest) dialTunnel() *tls.Conn {
	conn, err := tls.Dial("tcp", g.tunnelAddr, &tls.Config{RootCAs: g.pool, ServerName: "example.com"})
	if err != nil {
		g.t.Fatal(err)
	}
	g.t.Cleanup(func() { conn.Close() })
	return conn
}

// connect logs the node in. fp overrides the certificate fingerprint it
// signs, to imitate a proof made for another server.
func (n *fakeNode) connect(g *gatewayUnderTest, fp []byte) error {
	conn := g.dialTunnel()
	if fp == nil {
		sum := sha256.Sum256(conn.ConnectionState().PeerCertificates[0].Raw)
		fp = sum[:]
	}
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	var err error
	if n.sess, err = yamux.Client(conn, cfg); err != nil {
		return err
	}
	if n.ctrl, err = n.sess.OpenStream(); err != nil {
		return err
	}
	var msg relayproto.ControlMessage
	relayproto.WriteFrame(n.ctrl, relayproto.ControlMessage{Type: relayproto.TypeHello, Version: relayproto.Version, NodeID: n.id})
	if err := relayproto.ReadFrame(n.ctrl, relayproto.MaxControlFrame, &msg); err != nil {
		return err
	}
	signed := append([]byte("bandwidth-node-auth-v1\x00"), msg.Challenge...)
	signed = append(append(signed, fp...), n.id...)
	relayproto.WriteFrame(n.ctrl, relayproto.ControlMessage{Type: relayproto.TypeAuth, Signature: ed25519.Sign(n.key, signed)})
	msg = relayproto.ControlMessage{}
	if err := relayproto.ReadFrame(n.ctrl, relayproto.MaxControlFrame, &msg); err != nil {
		return err
	}
	if msg.Type != relayproto.TypeAuthOK {
		return errors.New(msg.Error)
	}
	sess, ctrl := n.sess, n.ctrl // a later connect replaces the fields
	go func() {
		for {
			var m relayproto.ControlMessage
			if relayproto.ReadFrame(ctrl, relayproto.MaxControlFrame, &m) != nil {
				return
			}
			n.policy <- m.DeniedDomains
		}
	}()
	go func() {
		for {
			st, err := sess.AcceptStream()
			if err != nil {
				return
			}
			go n.serve(st)
		}
	}()
	return nil
}

func (n *fakeNode) serve(st net.Conn) {
	defer st.Close()
	n.dials.Add(1)
	var req relayproto.DialRequest
	if relayproto.ReadFrame(st, relayproto.MaxControlFrame, &req) != nil {
		return
	}
	target, code := n.dial(req.Host, req.Port)
	relayproto.WriteFrame(st, relayproto.DialResponse{Code: code})
	if code != "" {
		return
	}
	defer target.Close()
	go func() {
		io.Copy(target, st)
		if cw, ok := target.(interface{ CloseWrite() error }); ok {
			cw.CloseWrite()
		}
	}()
	io.Copy(st, target)
}

func (g *gatewayUnderTest) mustConnect(n *fakeNode) {
	g.t.Helper()
	if err := n.connect(g, nil); err != nil {
		g.t.Fatalf("node %s: %v", n.id, err)
	}
	g.eventually("node "+n.id+" registered", func() bool {
		g.reg.mu.Lock()
		defer g.reg.mu.Unlock()
		return g.reg.nodes[n.id] != nil
	})
}

func (g *gatewayUnderTest) eventually(what string, ok func() bool) {
	g.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	g.t.Fatalf("timed out waiting for: %s", what)
}

// connect issues a raw CONNECT and returns the tunnel and the status.
func (g *gatewayUnderTest) connect(user, target string) (net.Conn, *bufio.Reader, *http.Response) {
	g.t.Helper()
	conn, err := tls.Dial("tcp", g.proxyAddr, &tls.Config{RootCAs: g.pool, ServerName: "example.com"})
	if err != nil {
		g.t.Fatal(err)
	}
	g.t.Cleanup(func() { conn.Close() })
	auth := ""
	if user != "" {
		auth = "Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(user+":")) + "\r\n"
	}
	fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n%s\r\n", target, target, auth)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: "CONNECT"})
	if err != nil {
		g.t.Fatal(err)
	}
	return conn, br, resp
}

func (g *gatewayUnderTest) status(user, target string) int {
	g.t.Helper()
	conn, _, resp := g.connect(user, target)
	conn.Close()
	return resp.StatusCode
}

func dialTo(addr string) func(string, uint16) (net.Conn, string) {
	return func(string, uint16) (net.Conn, string) {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			return nil, relayproto.CodeConnect
		}
		return c, ""
	}
}

func echoServer(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { io.Copy(c, c); c.(*net.TCPConn).CloseWrite() }()
		}
	}()
	return l.Addr().String()
}

// ---------------------------------------------------------------------
// The relay itself
// ---------------------------------------------------------------------

func TestHTTPSThroughProxyAndNode(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789abcdef"), 1<<16) // 1 MiB
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(payload) }))
	defer origin.Close()
	g := startGateway(t, nil)
	g.mustConnect(g.newNode("n1", dialTo(origin.Listener.Addr().String())))

	pool := g.pool.Clone()
	pool.AddCert(origin.Certificate())
	client := &http.Client{Transport: &http.Transport{
		Proxy:           http.ProxyURL(&url.URL{Scheme: "https", Host: g.proxyAddr, User: url.UserPassword(approvedKey, "")}),
		TLSClientConfig: &tls.Config{RootCAs: pool},
	}}
	for i := 0; i < 3; i++ {
		resp, err := client.Get("https://example.com/")
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if !bytes.Equal(got, payload) {
			t.Fatalf("payload corrupted: got %d bytes", len(got))
		}
	}
	client.CloseIdleConnections()
	g.eventually("session finalized", func() bool { _, f, _ := g.cp.totals(); return f == 1 })
	opened, _, n := g.cp.totals()
	if want := uint64(3 * len(payload)); opened != 1 || n < want || n > want+want/10 {
		t.Fatalf("%d sessions, %d bytes; want one session with a little over %d", opened, n, want)
	}
}

func TestByteCountAndHalfClose(t *testing.T) {
	g := startGateway(t, nil)
	g.mustConnect(g.newNode("n1", dialTo(echoServer(t))))
	conn, br, resp := g.connect(approvedKey, "example.com:443")
	if resp.StatusCode != 200 {
		t.Fatal(resp.Status)
	}
	sent := bytes.Repeat([]byte("x"), 300_000)
	go func() { conn.Write(sent); conn.(*tls.Conn).CloseWrite() }()
	got, err := io.ReadAll(br)
	if err != nil || !bytes.Equal(got, sent) {
		t.Fatalf("echoed %d bytes, %v", len(got), err)
	}
	g.eventually("finalize", func() bool { _, f, _ := g.cp.totals(); return f == 1 })
	if _, _, n := g.cp.totals(); n != 600_000 {
		t.Fatalf("counted %d bytes, want exactly 600000 (both directions)", n)
	}
}

func TestConcurrentConnectionsShareOneSession(t *testing.T) {
	g := startGateway(t, nil)
	g.mustConnect(g.newNode("n1", dialTo(echoServer(t))))
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		conn, br, resp := g.connect(approvedKey, "example.com:443")
		if resp.StatusCode != 200 {
			t.Fatal(resp.Status)
		}
		go func() {
			defer wg.Done()
			conn.Write([]byte("hello"))
			conn.(*tls.Conn).CloseWrite()
			io.ReadAll(br)
		}()
	}
	wg.Wait()
	g.eventually("finalize", func() bool { _, f, _ := g.cp.totals(); return f == 1 })
	if opened, _, n := g.cp.totals(); opened != 1 || n != 100 {
		t.Fatalf("%d sessions, %d bytes; want 1 and 100", opened, n)
	}
	g.cp.mu.Lock()
	defer g.cp.mu.Unlock()
	if g.cp.authorizes != 1 || g.cp.leases != 1 {
		t.Fatalf("%d authorize calls and %d leases, want 1 and 1", g.cp.authorizes, g.cp.leases)
	}
}

func TestSessionByteCap(t *testing.T) {
	g := startGateway(t, func(g *gatewayUnderTest) { g.sessions.maxBytes = 100_000 })
	g.mustConnect(g.newNode("n1", dialTo(echoServer(t))))
	conn, br, _ := g.connect(approvedKey, "example.com:443")
	go conn.Write(make([]byte, 1<<20))
	io.Copy(io.Discard, br)
	g.eventually("finalize", func() bool { _, f, _ := g.cp.totals(); return f == 1 })
	if _, _, n := g.cp.totals(); n != 100_000 {
		t.Fatalf("finalized %d bytes, want the 100000 cap", n)
	}
	if s := g.status(approvedKey, "example.com:443"); s != 200 {
		t.Fatalf("a capped session blocks the next connection: %d", s)
	}
}

func TestIdleConnectionIsClosed(t *testing.T) {
	g := startGateway(t, func(g *gatewayUnderTest) { g.in.idleTimeout = 100 * time.Millisecond })
	g.mustConnect(g.newNode("n1", dialTo(echoServer(t))))
	_, br, _ := g.connect(approvedKey, "example.com:443")
	start := time.Now()
	io.ReadAll(br)
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("idle connection lived %v", d)
	}
}

func TestShutdownFinalizesLiveSessions(t *testing.T) {
	g := startGateway(t, func(g *gatewayUnderTest) { g.sessions.linger = time.Hour })
	g.mustConnect(g.newNode("n1", dialTo(echoServer(t))))
	conn, br, _ := g.connect(approvedKey, "example.com:443")
	conn.Write([]byte("12345"))
	io.ReadFull(br, make([]byte, 5))
	g.stop()
	g.sessions.shutdown(5 * time.Second)
	if _, f, n := g.cp.totals(); f != 1 || n != 10 {
		t.Fatalf("finalized %d sessions, %d bytes; want 1 and 10", f, n)
	}
	if !g.cp.released {
		t.Fatal("unused credit was not handed back")
	}
}

// ---------------------------------------------------------------------
// Earnings cannot be farmed from the node side
// ---------------------------------------------------------------------

func TestNodeCannotEarnByPushingBytes(t *testing.T) {
	g := startGateway(t, nil)

	// The pre-Phase-3 protocol: length-prefixed session id and token, then
	// as many bytes as the node likes.
	legacy := g.dialTunnel()
	legacy.Write([]byte("\x00\x02s1\x00\x05token"))
	for i := 0; i < 32; i++ {
		if _, err := legacy.Write(make([]byte, 32<<10)); err != nil {
			break
		}
	}

	// An authenticated node opening its own data stream is disconnected.
	n := g.newNode("n1", dialTo("127.0.0.1:1"))
	g.mustConnect(n)
	st, err := n.sess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	st.Write(make([]byte, 100_000))
	select {
	case <-n.sess.CloseChan():
	case <-time.After(5 * time.Second):
		t.Fatal("node that opened its own stream was not disconnected")
	}
	if opened, _, bytes := g.cp.totals(); opened != 0 || bytes != 0 {
		t.Fatalf("pushing bytes opened %d sessions worth %d bytes", opened, bytes)
	}
}

func TestDataInventedAfterCustomerLeavesIsNotCounted(t *testing.T) {
	g := startGateway(t, nil)
	flood := func(string, uint16) (net.Conn, string) {
		a, b := net.Pipe()
		go func() {
			b.Read(make([]byte, 1)) // wait for the customer's first byte
			for {
				if _, err := b.Write(make([]byte, 32<<10)); err != nil {
					return
				}
			}
		}()
		return a, ""
	}
	g.mustConnect(g.newNode("n1", flood))
	conn, br, _ := g.connect(approvedKey, "example.com:443")
	conn.Write([]byte("x"))
	io.ReadFull(br, make([]byte, 1000))
	conn.Close()
	g.eventually("finalize", func() bool { _, f, _ := g.cp.totals(); return f == 1 })
	// Only what fitted in socket buffers before the close can count.
	if _, _, n := g.cp.totals(); n > 32<<20 {
		t.Fatalf("counted %d bytes for a customer who read 1000", n)
	}
}

// ---------------------------------------------------------------------
// Node authentication and lifecycle
// ---------------------------------------------------------------------

func TestNodeAuthentication(t *testing.T) {
	g := startGateway(t, nil)
	n := g.newNode("n1", nil)
	if err := n.connect(g, bytes.Repeat([]byte{1}, 32)); err == nil || err.Error() != "authentication failed" {
		t.Fatalf("proof made for another certificate: %v", err)
	}
	impostor := &fakeNode{id: "n1", policy: make(chan []string, 1)}
	_, impostor.key, _ = ed25519.GenerateKey(nil)
	if err := impostor.connect(g, nil); err == nil || err.Error() != "authentication failed" {
		t.Fatalf("wrong device key: %v", err)
	}
	g.cp.mu.Lock()
	g.cp.banned["n1"] = true
	g.cp.mu.Unlock()
	if err := n.connect(g, nil); err == nil || err.Error() != "node not eligible" {
		t.Fatalf("banned node: %v", err)
	}
	if len(g.reg.all()) != 0 {
		t.Fatal("a refused node was registered")
	}
}

func TestSilentTunnelIsDropped(t *testing.T) {
	g := startGateway(t, nil)
	conn := g.dialTunnel()
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.Copy(io.Discard, conn); err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			t.Fatal("a tunnel that never logs in was kept open")
		}
	}
}

func TestBanDisconnectsLiveNode(t *testing.T) {
	g := startGateway(t, nil)
	n := g.newNode("n1", nil)
	g.mustConnect(n)
	g.reg.checkNodes()
	if n.sess.IsClosed() {
		t.Fatal("eligible node was disconnected")
	}
	g.cp.mu.Lock()
	g.cp.banned["n1"] = true
	g.cp.mu.Unlock()
	g.reg.checkNodes()
	g.eventually("banned node gone", func() bool { return len(g.reg.all()) == 0 })
}

func TestReconnectReplacesOldTunnel(t *testing.T) {
	g := startGateway(t, nil)
	n := g.newNode("n1", dialTo(echoServer(t)))
	g.mustConnect(n)
	old := n.sess
	if err := n.connect(g, nil); err != nil {
		t.Fatal(err)
	}
	g.eventually("old tunnel closed", old.IsClosed)
	time.Sleep(50 * time.Millisecond) // let the old handler clean up
	if len(g.reg.all()) != 1 {
		t.Fatal("cleaning up the old tunnel removed the new one")
	}
	if s := g.status(approvedKey, "example.com:443"); s != 200 {
		t.Fatalf("status %d through the new tunnel", s)
	}
}

func TestPolicyIsPushedAndEnforced(t *testing.T) {
	g := startGateway(t, nil)
	n := g.newNode("n1", dialTo(echoServer(t)))
	g.mustConnect(n)
	if got := <-n.policy; len(got) != 1 || got[0] != "denied.example" {
		t.Fatalf("initial policy %v", got)
	}
	g.cp.mu.Lock()
	g.cp.denied = []string{"denied.example", "new.example"}
	g.cp.mu.Unlock()
	g.reg.refreshPolicy()
	if got := <-n.policy; len(got) != 2 {
		t.Fatalf("updated policy %v", got)
	}
	if s := g.status(approvedKey, "www.new.example:443"); s != 403 {
		t.Fatalf("newly denied domain: %d", s)
	}
}

// ---------------------------------------------------------------------
// Customer side
// ---------------------------------------------------------------------

func TestIngressRefusals(t *testing.T) {
	g := startGateway(t, nil)
	n := g.newNode("n1", func(host string, _ uint16) (net.Conn, string) {
		return nil, strings.TrimSuffix(host, ".example")
	})
	g.mustConnect(n)
	for _, c := range []struct {
		name, user, target string
		want               int
		dials              int32
	}{
		{"no credentials", "", "example.com:443", 407, 0},
		{"unknown key", "sk_test_nope", "example.com:443", 407, 0},
		{"customer not approved", pendingKey, "example.com:443", 403, 0},
		{"bad username option", approvedKey + "-colour-red", "example.com:443", 400, 0},
		{"no port", approvedKey, "example.com", 400, 0},
		{"port not allowed", approvedKey, "example.com:22", 403, 0},
		{"cloud metadata", approvedKey, "169.254.169.254:80", 403, 0},
		{"private address", approvedKey, "192.168.1.1:443", 403, 0},
		{"IPv6 loopback", approvedKey, "[::1]:443", 403, 0},
		{"denied domain", approvedKey, "login.denied.example:443", 403, 0},
		{"unknown country", approvedKey + "-country-ng", "example.com:443", 503, 0},
		{"node policy refusal", approvedKey, "denied:443", 403, 1},
		{"dns failure", approvedKey, "dns.example:443", 502, 1},
		{"connect failure", approvedKey, "connect.example:443", 502, 1},
		{"target timeout", approvedKey, "timeout.example:443", 504, 1},
		{"node busy, no other", approvedKey, "busy.example:443", 503, 1},
	} {
		before := n.dials.Load()
		if got := g.status(c.user, c.target); got != c.want {
			t.Errorf("%s: status %d, want %d", c.name, got, c.want)
		}
		if got := n.dials.Load() - before; got != c.dials {
			t.Errorf("%s: node was asked to dial %d times, want %d", c.name, got, c.dials)
		}
	}
}

func TestOnlyConnectIsServed(t *testing.T) {
	g := startGateway(t, nil)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: g.pool}}}
	resp, err := client.Get("https://" + g.proxyAddr + "/")
	if err != nil || resp.StatusCode != 405 {
		t.Fatalf("%v %v", resp, err)
	}
}

func TestNoPolicyMeansNoRelay(t *testing.T) {
	g := startGateway(t, nil)
	g.mustConnect(g.newNode("n1", dialTo(echoServer(t))))
	g.reg.policy.Store(nil)
	if s := g.status(approvedKey, "example.com:443"); s != 503 {
		t.Fatalf("relayed without a policy: %d", s)
	}
}

func TestFailoverStickinessAndCountry(t *testing.T) {
	g := startGateway(t, nil)
	echo := echoServer(t)
	nodes := map[string]*fakeNode{}
	for _, id := range []string{"a", "b", "ng-1"} {
		nodes[id] = g.newNode(id, dialTo(echo))
		g.mustConnect(nodes[id])
	}
	used := func() map[string]int32 {
		m := map[string]int32{}
		for id, n := range nodes {
			m[id] = n.dials.Swap(0)
		}
		return m
	}

	for i := 0; i < 8; i++ {
		if s := g.status(approvedKey+"-country-ng", "example.com:443"); s != 200 {
			t.Fatal(s)
		}
	}
	if u := used(); u["ng-1"] != 8 {
		t.Fatalf("country targeting used %v", u)
	}

	for i := 0; i < 8; i++ {
		g.status(approvedKey+"-session-abc", "example.com:443")
	}
	sticky := ""
	for id, c := range used() {
		if c == 8 {
			sticky = id
		}
	}
	if sticky == "" {
		t.Fatal("one sticky session was spread over several nodes")
	}

	// The sticky node becomes busy: the customer is moved, not refused.
	nodes[sticky].dial = func(string, uint16) (net.Conn, string) { return nil, relayproto.CodeBusy }
	if s := g.status(approvedKey+"-session-abc", "example.com:443"); s != 200 {
		t.Fatalf("no failover from a busy node: %d", s)
	}
}

func TestNodeStreamLimit(t *testing.T) {
	g := startGateway(t, func(g *gatewayUnderTest) { g.reg.maxStreams = 2 })
	g.mustConnect(g.newNode("n1", dialTo(echoServer(t))))
	first, _, _ := g.connect(approvedKey, "example.com:443")
	g.connect(approvedKey, "example.com:443")
	if s := g.status(approvedKey, "example.com:443"); s != 503 {
		t.Fatalf("third connection: %d, want 503", s)
	}
	first.Close()
	g.eventually("slot freed", func() bool { return g.status(approvedKey, "example.com:443") == 200 })
}

func TestParseProxyUser(t *testing.T) {
	u, err := parseProxyUser("sk_test_ab12-country-NG-session-abc123")
	if err != nil || u != (proxyUser{"sk_test_ab12", "NG", "abc123"}) {
		t.Fatalf("%+v %v", u, err)
	}
	for _, bad := range []string{"", "-country-ng", "k-country", "k-country-nga", "k-session-", "k-x-y"} {
		if _, err := parseProxyUser(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// ---------------------------------------------------------------------
// The connection limit
// ---------------------------------------------------------------------

func TestLimitListenerRefusesAndRecovers(t *testing.T) {
	raw, _ := net.Listen("tcp", "127.0.0.1:0")
	l := newLimitListener(raw, 1)
	defer l.Close()
	accepted := make(chan net.Conn, 3)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			accepted <- c
		}
	}()
	dial := func() net.Conn { c, _ := net.Dial("tcp", raw.Addr().String()); return c }
	dial()
	first := <-accepted
	if _, err := dial().Read(make([]byte, 1)); err == nil {
		t.Fatal("connection over the limit was served")
	}
	first.Close()
	first.Close() // a double close must not free two slots
	dial()
	<-accepted
	if len(l.slots) != 1 {
		t.Fatalf("%d slots in use, want 1", len(l.slots))
	}
}
