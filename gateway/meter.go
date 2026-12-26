package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log"
	"sync"
	"time"
)

// ---------------------------------------------------------------------
// Prepaid metering. The gateway relays a customer's traffic only against
// credit the control plane has set aside for it (a lease), and reports
// every session's running total on a timer. Because totals are reported,
// not increments, a repeated report changes nothing and a lost one is
// covered by the next. A crash loses at most one interval of traffic.
// ---------------------------------------------------------------------

// Why a customer's traffic is stopped. They end up in the audit log and in
// the answer to a CONNECT.
var (
	errNoCredit    = errors.New("no credit left")
	errDailyLimit  = errors.New("daily traffic limit reached")
	errNotApproved = errors.New("account not approved")
	errNoLease     = errors.New("temporarily unavailable") // control plane unreachable
	errCapReached  = errors.New("session byte cap reached")
	errStopped     = errors.New("connection closed")
)

const (
	// The control plane limits request bodies to 64 KB; a session total is
	// under 100 bytes and a customer id under 40.
	maxSessionsPerReport = 500
	maxLeasesPerReport   = 500

	reportKeepAlive = time.Minute     // report unchanged sessions this often, so they don't look abandoned
	refusalCacheTTL = 5 * time.Second // how soon a refused customer can be let in after a top-up
	shareRetry      = 200 * time.Millisecond
	renewRetry      = time.Second // pause before renewing early again after a failure
)

// customer is one customer's lease and usage on this gateway.
type customer struct {
	id string

	mu       sync.Mutex
	used     int64 // relayed, or reserved by a write in progress
	relayed  int64 // relayed, over all sessions
	limit    int64 // used may not pass this
	granted  int64 // size of the last lease
	full     bool  // the last lease was not cut short by credit or a limit
	expires  time.Time
	validFor time.Duration
	refusal  error // why the last lease was refused, until expires
	wants    bool  // ask for a lease in the next round
	failed   bool  // the last request got no answer
	retryAt  time.Time

	// Guarded by meter.mu.
	refs int // connections being set up or running, and unreported sessions
}

// stateLocked reports whether the customer may relay now, and if not, why.
// Neither means a lease has to be requested first.
func (c *customer) stateLocked(now time.Time) (ok bool, refusal error) {
	if now.After(c.expires) {
		return false, nil
	}
	return c.used < c.limit, c.refusal
}

type meter struct {
	cp        *controlPlane
	gatewayID string // new for every process, so a restart never inherits a lease
	interval  time.Duration

	kick chan struct{}

	mu        sync.Mutex
	customers map[string]*customer
	sessions  map[string]*relaySession // reported until their final total is acknowledged
	next      chan struct{}            // closed when the round that starts next has finished
}

func newMeter(cp *controlPlane, interval time.Duration) *meter {
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		log.Fatalf("no randomness: %v", err)
	}
	return &meter{cp: cp, gatewayID: hex.EncodeToString(id), interval: interval, kick: make(chan struct{}, 1),
		customers: map[string]*customer{}, sessions: map[string]*relaySession{}, next: make(chan struct{})}
}

// run reports on every tick, and at once when a customer needs a lease.
// Everyone who asks while a round is running shares the next one.
func (m *meter) run(ctx context.Context) {
	tick := time.NewTicker(m.interval)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
		case <-m.kick:
		case <-ctx.Done():
			return
		}
		m.round()
	}
}

func (m *meter) wake() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

// admit takes a reference to a customer that may relay now. The caller must
// drop it.
func (m *meter) admit(ctx context.Context, enterpriseID string) (*customer, error) {
	m.mu.Lock()
	c := m.customers[enterpriseID]
	if c == nil {
		c = &customer{id: enterpriseID}
		m.customers[enterpriseID] = c
	}
	c.refs++
	m.mu.Unlock()
	if err := m.ensure(ctx.Done(), c); err != nil {
		m.drop(c)
		return nil, err
	}
	return c, nil
}

func (m *meter) drop(c *customer) {
	m.mu.Lock()
	c.refs--
	m.mu.Unlock()
}

// ensure returns nil once the customer has credit to relay with. It gives up
// when the control plane refuses or can't be reached.
func (m *meter) ensure(stop <-chan struct{}, c *customer) error {
	for tries := 0; ; tries++ {
		if tries > 1 {
			// Granted, but the customer's other connections took all of it.
			select {
			case <-time.After(shareRetry):
			case <-stop:
				return errStopped
			}
		}
		m.mu.Lock()
		c.mu.Lock()
		ok, refusal := c.stateLocked(time.Now())
		failed := tries > 0 && c.failed
		c.wants = c.wants || !ok && refusal == nil && !failed
		c.mu.Unlock()
		round := m.next
		m.mu.Unlock()
		switch {
		case refusal != nil:
			return refusal
		case ok:
			return nil
		case failed:
			return errNoLease
		}
		m.wake()
		select {
		case <-round:
		case <-stop:
			return errStopped
		}
	}
}

// reserve sets aside credit for relaying up to n bytes and returns for how
// many. Reserving before writing is what keeps a customer from going below
// zero, however many connections it has. settle must follow.
func (m *meter) reserve(stop <-chan struct{}, s *relaySession, n int) (int, error) {
	c := s.customer
	for {
		now := time.Now()
		c.mu.Lock()
		room := s.cap - s.reserved
		if room <= 0 {
			c.mu.Unlock()
			return 0, errCapReached
		}
		if ok, refusal := c.stateLocked(now); ok && refusal == nil {
			got := min(int64(n), room, c.limit-c.used)
			c.used += got
			s.reserved += got
			// Renew before the lease runs out, so that traffic never waits.
			early := c.full && !c.wants && c.limit-c.used < c.granted/2 && now.After(c.retryAt)
			if early {
				c.wants = true
			}
			c.mu.Unlock()
			if early {
				m.wake()
			}
			return int(got), nil
		}
		c.mu.Unlock()
		if err := m.ensure(stop, c); err != nil {
			return 0, err
		}
	}
}

// settle records how much of a reservation was really relayed.
func (m *meter) settle(s *relaySession, reserved, relayed int) {
	c := s.customer
	c.mu.Lock()
	defer c.mu.Unlock()
	c.used -= int64(reserved - relayed)
	s.reserved -= int64(reserved - relayed)
	c.relayed += int64(relayed)
	s.bytes += int64(relayed)
}

// track starts reporting a session.
func (m *meter) track(s *relaySession) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s.customer.refs++
	s.reportedAt = time.Now()
	m.sessions[s.id] = s
}

// end marks a session as over. No connection may be using it. Its total is
// reported until the control plane acknowledges it.
func (m *meter) end(s *relaySession) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s.final = true
}

type sessionTotal struct {
	SessionID string
	Bytes     int64
	Final     bool

	session *relaySession
}

// round reports every session that changed, then renews leases. It is only
// called from one goroutine at a time.
func (m *meter) round() {
	now := time.Now()
	var totals []sessionTotal
	var wanting []*customer
	relayed := map[*customer]int64{} // at the time of this report

	m.mu.Lock()
	done := m.next
	m.next = make(chan struct{})
	byCustomer := map[*customer][]*relaySession{}
	for _, s := range m.sessions {
		byCustomer[s.customer] = append(byCustomer[s.customer], s)
	}
	for id, c := range m.customers {
		c.mu.Lock()
		// All of a customer's totals are read together, so their sum is
		// exactly what the control plane will know when it grants a lease.
		relayed[c] = c.relayed
		for _, s := range byCustomer[c] {
			if s.bytes != s.reported || s.final || now.Sub(s.reportedAt) >= reportKeepAlive {
				totals = append(totals, sessionTotal{s.id, s.bytes, s.final, s})
			}
		}
		active := len(byCustomer[c]) > 0 && c.refusal == nil && c.expires.Sub(now) < c.validFor/2 && now.After(c.retryAt)
		if c.wants || active {
			c.wants = false
			wanting = append(wanting, c)
		} else if c.refs == 0 && now.After(c.expires) {
			delete(m.customers, id)
		}
		c.mu.Unlock()
	}
	m.mu.Unlock()
	defer close(done)

	if err := m.report(totals); err != nil {
		log.Printf("usage report failed, will retry: %v", err)
		postpone(wanting)
		return
	}
	for start := 0; start < len(wanting); start += maxLeasesPerReport {
		m.renew(wanting[start:min(start+maxLeasesPerReport, len(wanting))], relayed)
	}
}

func (m *meter) report(totals []sessionTotal) error {
	for start := 0; start < len(totals); start += maxSessionsPerReport {
		batch := totals[start:min(start+maxSessionsPerReport, len(totals))]
		if _, err := m.cp.reportUsage(usageReport{GatewayID: m.gatewayID, Sessions: batch}); err != nil {
			return err
		}
		m.mu.Lock()
		for _, t := range batch {
			t.session.reported, t.session.reportedAt = t.Bytes, time.Now()
			if t.Final {
				delete(m.sessions, t.SessionID)
				t.session.customer.refs--
				log.Printf("session %s ended GATEWAY_CONFIRMED_BYTES=%d", t.SessionID, t.Bytes)
			}
		}
		m.mu.Unlock()
	}
	return nil
}

func (m *meter) renew(customers []*customer, relayed map[*customer]int64) {
	ids := make([]string, len(customers))
	for i, c := range customers {
		ids[i] = c.id
	}
	sent := time.Now() // expiry counts from here, so ours is never the later one
	leases, err := m.cp.reportUsage(usageReport{GatewayID: m.gatewayID, Leases: ids})
	if err != nil {
		log.Printf("lease renewal failed, will retry: %v", err)
		postpone(customers)
		return
	}
	for _, c := range customers {
		l, ok := leases[c.id]
		if !ok {
			postpone([]*customer{c})
			continue
		}
		c.mu.Lock()
		// On top of what was reported. Bytes relayed since then, or being
		// written now, are already in used and so come out of this lease.
		c.limit = relayed[c] + l.RemainingBytes
		c.granted, c.full = l.RemainingBytes, l.Full
		c.validFor = time.Duration(l.ValidSeconds) * time.Second
		c.expires = sent.Add(c.validFor)
		c.refusal, c.failed = nil, false
		if l.Refusal != "" {
			c.refusal = refusalError(l.Refusal)
			c.expires = sent.Add(refusalCacheTTL)
		}
		c.mu.Unlock()
	}
}

func postpone(customers []*customer) {
	for _, c := range customers {
		c.mu.Lock()
		c.failed, c.retryAt = true, time.Now().Add(renewRetry)
		c.mu.Unlock()
	}
}

func refusalError(code string) error {
	switch code {
	case "no_credit":
		return errNoCredit
	case "daily_limit":
		return errDailyLimit
	default:
		return errNotApproved
	}
}

// shutdown reports until every session is acknowledged, then hands back
// unused credit. Every session must have ended or be about to. Call it with
// run still going.
func (m *meter) shutdown(timeout time.Duration) {
	deadline := time.After(timeout)
	for {
		m.mu.Lock()
		round, left := m.next, len(m.sessions)
		m.mu.Unlock()
		if left == 0 {
			break
		}
		m.wake()
		select {
		case <-round:
		case <-deadline:
			m.logUnreported()
			return
		}
		m.mu.Lock()
		left = len(m.sessions)
		m.mu.Unlock()
		if left > 0 {
			time.Sleep(100 * time.Millisecond) // a connection still closing, or the control plane is away
		}
	}
	if _, err := m.cp.reportUsage(usageReport{GatewayID: m.gatewayID, Release: true}); err != nil {
		log.Printf("could not release unused credit, it frees itself in a few minutes: %v", err)
	}
}

func (m *meter) logUnreported() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, s := range m.sessions {
		s.customer.mu.Lock()
		log.Printf("session %s NOT REPORTED: GATEWAY_CONFIRMED_BYTES=%d must be sent by hand to /v1/internal/relay/usage", id, s.bytes)
		s.customer.mu.Unlock()
	}
}
