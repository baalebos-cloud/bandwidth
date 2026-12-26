package main

import (
	"encoding/json"
	"io"
	"sync"
	"testing"
	"time"
)

// echo sends n bytes through a new connection and returns how many came
// back before it was closed.
func (g *gatewayUnderTest) echo(n int) (int64, int) {
	conn, br, resp := g.connect(approvedKey, "example.com:443")
	defer conn.Close()
	if resp.StatusCode != 200 {
		return 0, resp.StatusCode
	}
	go func() {
		conn.Write(make([]byte, n))
		conn.(interface{ CloseWrite() error }).CloseWrite()
	}()
	got, _ := io.Copy(io.Discard, br)
	return got, 200
}

func (g *gatewayUnderTest) bytes() int64 {
	_, _, n := g.cp.totals()
	return int64(n)
}

func (g *gatewayUnderTest) allReported() {
	g.t.Helper()
	g.eventually("every session reported", func() bool { o, f, _ := g.cp.totals(); return o > 0 && o == f })
}

func TestCustomerStopsExactlyAtZeroCredit(t *testing.T) {
	const credit = 5_000_000
	g := startGateway(t, nil)
	g.cp.set(func() { g.cp.credit, g.cp.maxLease = credit, 1_000_000 })
	g.mustConnect(g.newNode("n1", dialTo(echoServer(t))))

	// Several connections compete for the last bytes.
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); g.echo(1 << 20) }()
	}
	wg.Wait()
	g.allReported()
	if n := g.bytes(); n > credit || n < credit-64<<10 {
		t.Fatalf("relayed %d bytes on %d of credit", n, credit)
	}
	for g.bytes() < credit { // one connection alone can use up the rest
		if _, status := g.echo(1 << 20); status != 200 {
			break
		}
		g.allReported()
	}
	if n := g.bytes(); n != credit {
		t.Fatalf("relayed %d bytes on %d of credit", n, credit)
	}
	if s := g.status(approvedKey, "example.com:443"); s != 402 {
		t.Fatalf("status %d at zero credit, want 402", s)
	}
	opened, _, _ := g.cp.totals()
	g.status(approvedKey, "example.com:443")
	if again, _, _ := g.cp.totals(); again != opened {
		t.Fatal("a session was opened for a customer without credit")
	}

	// A top-up lets the customer back in within seconds.
	g.cp.set(func() { g.cp.credit += 1 << 30 })
	time.Sleep(refusalCacheTTL + 50*time.Millisecond)
	if n, status := g.echo(1000); n != 1000 || status != 200 {
		t.Fatalf("after a top-up: %d bytes, status %d", n, status)
	}
}

func TestLeaseRefusalStatuses(t *testing.T) {
	for refusal, want := range map[string]int{"no_credit": 402, "daily_limit": 429, "not_approved": 403} {
		g := startGateway(t, nil)
		g.cp.set(func() { g.cp.refusal = refusal })
		n := g.newNode("n1", dialTo(echoServer(t)))
		g.mustConnect(n)
		if s := g.status(approvedKey, "example.com:443"); s != want {
			t.Errorf("%s: status %d, want %d", refusal, s, want)
		}
		if n.dials.Load() != 0 {
			t.Errorf("%s: a node was used", refusal)
		}
	}
}

// Many leases' worth of traffic flows without a gap, and is counted exactly.
func TestLeaseRenewsUnderLoad(t *testing.T) {
	g := startGateway(t, nil)
	g.cp.set(func() { g.cp.maxLease = 4 << 20 })
	g.mustConnect(g.newNode("n1", dialTo(echoServer(t))))
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if n, _ := g.echo(16 << 20); n != 16<<20 {
				t.Errorf("echoed %d bytes", n)
			}
		}()
	}
	wg.Wait()
	g.allReported()
	if n := g.bytes(); n != 4*2*16<<20 {
		t.Fatalf("counted %d bytes, want %d", n, 4*2*16<<20)
	}
}

func TestRunningTotalsAreReportedBeforeTheEnd(t *testing.T) {
	g := startGateway(t, nil)
	g.mustConnect(g.newNode("n1", dialTo(echoServer(t))))
	conn, br, _ := g.connect(approvedKey, "example.com:443")
	conn.Write(make([]byte, 5000))
	io.ReadFull(br, make([]byte, 5000))
	g.eventually("live session reported", func() bool { return g.bytes() == 10_000 })
	if _, finalized, _ := g.cp.totals(); finalized != 0 {
		t.Fatal("a live session was reported as ended")
	}
	// Nothing changed since, so there is nothing to send.
	g.cp.mu.Lock()
	before := g.cp.reports
	g.cp.mu.Unlock()
	time.Sleep(200 * time.Millisecond)
	g.cp.mu.Lock()
	defer g.cp.mu.Unlock()
	if g.cp.reports > before {
		t.Fatalf("%d reports while nothing happened", g.cp.reports-before)
	}
}

func TestControlPlaneOutage(t *testing.T) {
	g := startGateway(t, nil)
	g.cp.set(func() { g.cp.maxLease = 1_000_000 })
	g.mustConnect(g.newNode("n1", dialTo(echoServer(t))))
	if n, _ := g.echo(1000); n != 1000 {
		t.Fatal("no traffic before the outage")
	}
	g.allReported()

	// Relaying goes on, on the lease already held, and then stops.
	g.cp.set(func() { g.cp.down = true })
	if n, status := g.echo(100_000); n != 100_000 || status != 200 {
		t.Fatalf("during the outage: %d bytes, status %d", n, status)
	}
	if n, _ := g.echo(10 << 20); n > 1_000_000 {
		t.Fatalf("%d bytes relayed beyond the lease", n)
	}
	if s := g.status(approvedKey, "example.com:443"); s != 503 {
		t.Fatalf("status %d with the lease used up, want 503", s)
	}

	// Everything relayed meanwhile is reported once it is back.
	g.cp.set(func() { g.cp.down = false })
	g.allReported()
	if n := g.bytes(); n < 202_000 || n > 1_002_000 {
		t.Fatalf("%d bytes reported after the outage", n)
	}
	if n, status := g.echo(1000); n != 1000 || status != 200 {
		t.Fatalf("after the outage: %d bytes, status %d", n, status)
	}
}

func TestExpiredLeaseIsNotUsed(t *testing.T) {
	g := startGateway(t, nil)
	g.cp.set(func() { g.cp.ttl = 1 })
	g.mustConnect(g.newNode("n1", dialTo(echoServer(t))))
	conn, br, _ := g.connect(approvedKey, "example.com:443")
	conn.Write([]byte("x"))
	io.ReadFull(br, make([]byte, 1))
	time.Sleep(1500 * time.Millisecond) // renewed meanwhile, being in use
	conn.Write([]byte("y"))
	if _, err := io.ReadFull(br, make([]byte, 1)); err != nil {
		t.Fatalf("an open connection lost its lease: %v", err)
	}
	g.cp.set(func() { g.cp.down = true })
	time.Sleep(1100 * time.Millisecond)
	conn.Write([]byte("z"))
	if n, _ := io.Copy(io.Discard, br); n != 0 {
		t.Fatal("bytes relayed on an expired lease")
	}
}

func TestUnreportedSessionsSurviveShutdownOutage(t *testing.T) {
	g := startGateway(t, nil)
	g.mustConnect(g.newNode("n1", dialTo(echoServer(t))))
	conn, br, _ := g.connect(approvedKey, "example.com:443")
	g.cp.set(func() { g.cp.down = true })
	conn.Write([]byte("12345"))
	io.ReadFull(br, make([]byte, 5))
	time.AfterFunc(500*time.Millisecond, func() { g.cp.set(func() { g.cp.down = false }) })
	g.stop()
	g.sessions.shutdown(5 * time.Second)
	if _, f, n := g.cp.totals(); f != 1 || n != 10 {
		t.Fatalf("finalized %d sessions, %d bytes; want 1 and 10", f, n)
	}
}

// A customer that stops reading must not be charged for what it never took.
func TestStalledWritesAreRefunded(t *testing.T) {
	m := newMeter(nil, time.Hour)
	c := &customer{id: "e", limit: 1000, expires: time.Now().Add(time.Hour)}
	s := &relaySession{customer: c, cap: 1 << 20}
	n, err := m.reserve(nil, s, 32<<10)
	if n != 1000 || err != nil {
		t.Fatalf("reserved %d, %v", n, err)
	}
	m.settle(s, n, 400)
	if c.used != 400 || c.relayed != 400 || s.bytes != 400 || s.reserved != 400 {
		t.Fatalf("customer %d/%d, session %d/%d", c.used, c.relayed, s.bytes, s.reserved)
	}
	if n, _ := m.reserve(nil, s, 32<<10); n != 600 {
		t.Fatalf("reserved %d of the refunded credit, want 600", n)
	}
}

// Reports must fit the control plane's 64 KB request limit.
func TestLargeReportsAreSplit(t *testing.T) {
	big := make([]sessionTotal, maxSessionsPerReport)
	for i := range big {
		big[i] = sessionTotal{SessionID: "00000000-0000-0000-0000-000000000000", Bytes: 1 << 50, Final: false}
	}
	ids := make([]string, maxLeasesPerReport)
	for i := range ids {
		ids[i] = "00000000-0000-0000-0000-000000000000"
	}
	for _, r := range []usageReport{{GatewayID: "0123456789abcdef0123456789abcdef", Sessions: big}, {GatewayID: "0123456789abcdef0123456789abcdef", Leases: ids}} {
		if b, _ := json.Marshal(r); len(b) > 64<<10 {
			t.Errorf("a full report is %d bytes", len(b))
		}
	}
}
