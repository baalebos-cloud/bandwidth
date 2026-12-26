package main

import (
	"errors"
	"sync"
	"time"
)

// relaySession is one control-plane bandwidth session: the traffic of one
// customer over one node. Connections are pooled into a session, because
// one page load opens dozens of them and each would otherwise be a separate
// control-plane call and database row.
type relaySession struct {
	id       string
	key      sessionKey
	customer *customer
	cap      int64

	// Guarded by customer.mu.
	bytes    int64 // relayed so far: this is what the customer pays for
	reserved int64 // relayed, or reserved by a write in progress

	// Guarded by meter.mu.
	reported   int64 // the last total the control plane acknowledged
	reportedAt time.Time
	final      bool

	ready chan struct{} // closed once id or err is set
	err   error

	// Guarded by sessionManager.mu.
	refs    int
	opened  time.Time
	retired bool // no new connections; ends with its last one
	done    bool // handed to the meter as ended
	linger  *time.Timer
}

type sessionKey struct{ enterpriseID, nodeID string }

func (s *relaySession) full() bool {
	s.customer.mu.Lock()
	defer s.customer.mu.Unlock()
	return s.reserved >= s.cap
}

type sessionManager struct {
	cp       *controlPlane
	meter    *meter
	linger   time.Duration // how long an idle session waits for another connection
	maxAge   time.Duration // after this, new connections get a new session
	maxBytes int64

	mu      sync.Mutex
	current map[sessionKey]*relaySession
	closing bool
}

func newSessionManager(cp *controlPlane, meter *meter, linger, maxAge time.Duration, maxBytes int64) *sessionManager {
	return &sessionManager{cp: cp, meter: meter, linger: linger, maxAge: maxAge, maxBytes: maxBytes,
		current: map[sessionKey]*relaySession{}}
}

// acquire returns the current session for this customer and node, opening
// one with the control plane (which applies the KYB and node gates) if
// needed. The caller must release it when its connection ends, and hold its
// reference to the customer until then.
func (m *sessionManager) acquire(c *customer, apiKey, nodeID string) (*relaySession, error) {
	key := sessionKey{c.id, nodeID}
	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()
		return nil, errors.New("gateway shutting down")
	}
	s := m.current[key]
	if s != nil && (time.Since(s.opened) > m.maxAge || s.full()) {
		m.retireLocked(s)
		s = nil
	}
	if s != nil {
		s.refs++
		if s.linger != nil {
			s.linger.Stop()
		}
		m.mu.Unlock()
		<-s.ready
		return s, s.err
	}
	s = &relaySession{key: key, customer: c, cap: m.maxBytes, ready: make(chan struct{}), refs: 1, opened: time.Now()}
	m.current[key] = s
	m.mu.Unlock()

	id, err := m.cp.openSession(m.meter.gatewayID, apiKey, nodeID)
	m.mu.Lock()
	s.id, s.err = id, err
	if err != nil {
		if m.current[key] == s {
			delete(m.current, key)
		}
	} else {
		m.meter.track(s)
	}
	m.mu.Unlock()
	close(s.ready)
	return s, err
}

// release must be called once per successful acquire.
func (m *sessionManager) release(s *relaySession) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s.refs--
	if s.refs > 0 {
		return
	}
	if s.retired || m.closing {
		m.retireLocked(s)
		return
	}
	s.linger = time.AfterFunc(m.linger, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if s.refs == 0 {
			m.retireLocked(s)
		}
	})
}

// retireLocked stops new connections joining s, and ends it if no
// connection is using it.
func (m *sessionManager) retireLocked(s *relaySession) {
	s.retired = true
	if m.current[s.key] == s {
		delete(m.current, s.key)
	}
	if s.refs > 0 || s.done {
		return
	}
	s.done = true
	m.meter.end(s)
}

// shutdown ends every session and reports it, waiting up to timeout.
// Connections must already have been told to stop.
func (m *sessionManager) shutdown(timeout time.Duration) {
	m.mu.Lock()
	m.closing = true
	for _, s := range m.current {
		if s.refs == 0 {
			m.retireLocked(s)
		}
	}
	m.mu.Unlock()
	m.meter.shutdown(timeout)
}
