package main

import (
	"context"
	"errors"
	"log"
	"sync"
	"sync/atomic"
	"time"
)

// relaySession is one control-plane bandwidth session: the traffic of one
// customer over one node. Connections are pooled into a session, because
// one page load opens dozens of them and each would otherwise be its own
// ledger booking, rounded down to nothing.
type relaySession struct {
	id    string
	key   sessionKey
	bytes atomic.Uint64
	cap   uint64

	ready chan struct{} // closed once id or err is set
	err   error

	// Guarded by sessionManager.mu.
	refs    int
	opened  time.Time
	retired bool // no new connections; finalize when the last one ends
	done    bool // finalize has started
	linger  *time.Timer
}

type sessionKey struct{ enterpriseID, nodeID string }

// count adds relayed bytes and reports whether the session may carry more.
func (s *relaySession) count(n int) bool {
	return s.bytes.Add(uint64(n)) < s.cap
}

type sessionManager struct {
	cp       *controlPlane
	linger   time.Duration // how long an idle session waits for another connection
	maxAge   time.Duration // after this, new connections get a new session
	maxBytes uint64

	mu      sync.Mutex
	current map[sessionKey]*relaySession
	closing bool
	open    sync.WaitGroup // sessions not yet finalized
	ctx     context.Context
	cancel  context.CancelFunc
}

func newSessionManager(cp *controlPlane, linger, maxAge time.Duration, maxBytes uint64) *sessionManager {
	ctx, cancel := context.WithCancel(context.Background())
	return &sessionManager{cp: cp, linger: linger, maxAge: maxAge, maxBytes: maxBytes,
		current: map[sessionKey]*relaySession{}, ctx: ctx, cancel: cancel}
}

// acquire returns the current session for this customer and node, opening
// one with the control plane (which applies the KYB and node gates) if
// needed. The caller must release it when its connection ends.
func (m *sessionManager) acquire(enterpriseID, apiKey, nodeID string) (*relaySession, error) {
	key := sessionKey{enterpriseID, nodeID}
	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()
		return nil, errors.New("gateway shutting down")
	}
	s := m.current[key]
	if s != nil && (time.Since(s.opened) > m.maxAge || s.bytes.Load() >= s.cap) {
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
	s = &relaySession{key: key, cap: m.maxBytes, ready: make(chan struct{}), refs: 1, opened: time.Now()}
	m.current[key] = s
	m.mu.Unlock()

	id, err := m.cp.openSession(apiKey, nodeID)
	m.mu.Lock()
	s.id, s.err = id, err
	if err != nil {
		if m.current[key] == s {
			delete(m.current, key)
		}
	} else {
		m.open.Add(1)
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

// retireLocked stops new connections joining s, and finalizes it if no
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
	go func() {
		defer m.open.Done()
		// Connections stop at the cap, but the last chunk may cross it.
		n := min(s.bytes.Load(), s.cap)
		log.Printf("session %s ended GATEWAY_CONFIRMED_BYTES=%d", s.id, n)
		m.cp.finalize(m.ctx, s.id, n)
	}()
}

// shutdown finalizes every session, waiting up to timeout. Connections
// must already have been told to stop.
func (m *sessionManager) shutdown(timeout time.Duration) {
	m.mu.Lock()
	m.closing = true
	for _, s := range m.current {
		if s.refs == 0 {
			m.retireLocked(s)
		}
	}
	m.mu.Unlock()
	done := make(chan struct{})
	go func() { m.open.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(timeout):
		log.Printf("shutdown: some sessions were not finalized within %v", timeout)
	}
	m.cancel()
}
