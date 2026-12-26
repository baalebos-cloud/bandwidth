package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gateway/relayproto"
)

// ---------------------------------------------------------------------
// Customer side: a standard HTTPS forward proxy. Only CONNECT is
// supported, so the customer's own TLS runs end to end and the gateway
// never sees plaintext.
// ---------------------------------------------------------------------

type ingress struct {
	cp       *controlPlane
	reg      *registry
	sessions *sessionManager
	meter    *meter
	auth     *authCache
	audit    *slog.Logger

	allowedPorts map[uint16]bool
	dialTimeout  time.Duration
	idleTimeout  time.Duration
	maxStreamAge time.Duration
	ctx          context.Context // cancelled at shutdown
}

// proxyUser is the proxy username: the API key, then optional
// "-name-value" pairs, e.g. "sk_test_ab12-country-ng-session-abc123".
type proxyUser struct{ apiKey, country, session string }

var (
	countryPattern = regexp.MustCompile(`^[a-zA-Z]{2}$`)
	sessionPattern = regexp.MustCompile(`^[a-zA-Z0-9_]{1,64}$`)
)

func parseProxyUser(username string) (proxyUser, error) {
	parts := strings.Split(username, "-")
	u := proxyUser{apiKey: parts[0]}
	opts := parts[1:]
	if u.apiKey == "" || len(opts)%2 != 0 {
		return u, errors.New("malformed proxy username")
	}
	for i := 0; i < len(opts); i += 2 {
		value := opts[i+1]
		switch {
		case opts[i] == "country" && countryPattern.MatchString(value):
			u.country = value
		case opts[i] == "session" && sessionPattern.MatchString(value):
			u.session = value
		default:
			return u, errors.New("unknown or invalid option in proxy username")
		}
	}
	return u, nil
}

func proxyUsername(r *http.Request) (string, bool) {
	scheme, cred, _ := strings.Cut(r.Header.Get("Proxy-Authorization"), " ")
	if !strings.EqualFold(scheme, "Basic") {
		return "", false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(cred))
	if err != nil {
		return "", false
	}
	user, _, _ := strings.Cut(string(raw), ":")
	return user, user != ""
}

// authCache remembers approved API keys briefly, so a page load does not
// cost one control-plane call per connection. Refusals are never cached.
// The TTL bounds how long a revoked key keeps working.
type authCache struct {
	cp  *controlPlane
	ttl time.Duration
	mu  sync.Mutex
	ok  map[[32]byte]authEntry
}

type authEntry struct {
	enterpriseID string
	expires      time.Time
}

func newAuthCache(cp *controlPlane, ttl time.Duration) *authCache {
	return &authCache{cp: cp, ttl: ttl, ok: map[[32]byte]authEntry{}}
}

func (a *authCache) authorize(apiKey string) (string, error) {
	h := sha256.Sum256([]byte(apiKey))
	now := time.Now()
	a.mu.Lock()
	e, found := a.ok[h]
	a.mu.Unlock()
	if found && now.Before(e.expires) {
		return e.enterpriseID, nil
	}
	id, err := a.cp.authorize(apiKey)
	if err != nil {
		return "", err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for k, e := range a.ok {
		if now.After(e.expires) {
			delete(a.ok, k)
		}
	}
	a.ok[h] = authEntry{id, now.Add(a.ttl)}
	return id, nil
}

// refuse answers a CONNECT. Most clients only surface the status, so the
// reason is also in a header that `curl -v` shows.
func refuse(w http.ResponseWriter, status int, reason string) {
	w.Header().Set("X-Relay-Error", reason)
	http.Error(w, reason, status)
}

func (in *ingress) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect {
		w.Header().Set("Allow", http.MethodConnect)
		refuse(w, http.StatusMethodNotAllowed, "only CONNECT is supported")
		return
	}
	username, ok := proxyUsername(r)
	if !ok {
		w.Header().Set("Proxy-Authenticate", `Basic realm="relay"`)
		refuse(w, http.StatusProxyAuthRequired, "API key required as the proxy username")
		return
	}
	user, err := parseProxyUser(username)
	if err != nil {
		refuse(w, http.StatusBadRequest, err.Error())
		return
	}
	enterpriseID, err := in.auth.authorize(user.apiKey)
	switch {
	case errors.Is(err, errUnauthorized):
		w.Header().Set("Proxy-Authenticate", `Basic realm="relay"`)
		refuse(w, http.StatusProxyAuthRequired, "unknown API key")
		return
	case errors.Is(err, errForbidden):
		refuse(w, http.StatusForbidden, "account not approved")
		return
	case err != nil:
		log.Printf("authorize failed: %v", err)
		refuse(w, http.StatusServiceUnavailable, "temporarily unavailable")
		return
	}

	rec := auditRecord{start: time.Now(), enterpriseID: enterpriseID, target: r.Host}
	defer func() { rec.log(in.audit) }()
	fail := func(status int, reason string) {
		rec.result = reason
		refuse(w, status, reason)
	}

	policy := in.reg.policy.Load()
	if policy == nil {
		fail(http.StatusServiceUnavailable, "egress policy not loaded yet")
		return
	}
	host, portStr, err := net.SplitHostPort(r.Host)
	port, perr := strconv.ParseUint(portStr, 10, 16)
	if err != nil || perr != nil {
		fail(http.StatusBadRequest, "target must be host:port")
		return
	}
	host, err = policy.Check(host, uint16(port), in.allowedPorts)
	if err != nil {
		fail(http.StatusForbidden, err.Error())
		return
	}

	c, status, reason := in.connect(enterpriseID, user, host, uint16(port))
	if c == nil {
		fail(status, reason)
		return
	}
	defer c.close()
	rec.nodeID, rec.sessionID = c.node.id, c.session.id

	hj, ok := w.(http.Hijacker)
	if !ok {
		fail(http.StatusInternalServerError, "connection cannot be tunnelled")
		return
	}
	client, buffered, err := hj.Hijack()
	if err != nil {
		rec.result = "hijack: " + err.Error()
		return
	}
	defer client.Close()
	client.SetDeadline(time.Time{})
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		rec.result = "client gone"
		return
	}
	// Read through the server's buffer: a client may send its first bytes
	// together with the CONNECT.
	rec.up, rec.down, rec.result = relay(in.ctx, client, buffered.Reader, c.stream, in.meter, c.session, in.idleTimeout, in.maxStreamAge)
}

// connection is a target reached through a node, with its reservations.
type connection struct {
	in      *ingress
	node    *node
	session *relaySession
	stream  net.Conn
}

func (c *connection) close() {
	c.stream.Close()
	c.in.sessions.release(c.session)
	c.in.meter.drop(c.session.customer)
	c.in.reg.done(c.node)
}

const maxNodeAttempts = 3

func refusalStatus(err error) int {
	switch err {
	case errNoCredit:
		return http.StatusPaymentRequired
	case errDailyLimit:
		return http.StatusTooManyRequests
	case errNotApproved:
		return http.StatusForbidden
	}
	return http.StatusServiceUnavailable
}

// connect picks a node and has it dial the target. If the node itself is
// the problem (gone, busy, no longer eligible) another one is tried; if
// the target is the problem the customer gets that answer.
func (in *ingress) connect(enterpriseID string, user proxyUser, host string, port uint16) (*connection, int, string) {
	// Credit comes first: nothing is set up for a customer who can't pay.
	cust, err := in.meter.admit(in.ctx, enterpriseID)
	if err != nil {
		return nil, refusalStatus(err), err.Error()
	}
	connected := false
	defer func() {
		if !connected {
			in.meter.drop(cust)
		}
	}()

	stickyKey := ""
	if user.session != "" {
		stickyKey = enterpriseID + "/" + strings.ToLower(user.country) + "/" + user.session
	}
	var tried []*node
	for len(tried) < maxNodeAttempts {
		n := in.reg.pick(user.country, stickyKey, tried)
		if n == nil {
			break
		}
		tried = append(tried, n)
		// The session comes first: nothing leaves a node for a customer
		// the control plane has not cleared to use that node.
		sess, err := in.sessions.acquire(cust, user.apiKey, n.id)
		if err != nil {
			in.reg.done(n)
			switch {
			case errors.Is(err, errIneligible):
				continue
			case errors.Is(err, errForbidden), errors.Is(err, errUnauthorized):
				return nil, http.StatusForbidden, "account not approved"
			}
			log.Printf("could not open a session on node %s: %v", n.id, err)
			return nil, http.StatusServiceUnavailable, "temporarily unavailable"
		}
		stream, code, err := n.dial(host, port, in.dialTimeout)
		if err == nil && code == "" {
			connected = true
			return &connection{in, n, sess, stream}, 0, ""
		}
		in.sessions.release(sess)
		in.reg.done(n)
		if err != nil {
			log.Printf("node %s failed to serve a connection: %v", n.id, err)
			continue
		}
		switch code {
		case relayproto.CodeBusy:
			continue
		case relayproto.CodeDenied:
			return nil, http.StatusForbidden, "target refused by the node's egress policy"
		case relayproto.CodeDNS:
			return nil, http.StatusBadGateway, "target name did not resolve"
		case relayproto.CodeTimeout:
			return nil, http.StatusGatewayTimeout, "target timed out"
		default:
			return nil, http.StatusBadGateway, "could not connect to the target"
		}
	}
	return nil, http.StatusServiceUnavailable, "no node available"
}

// relay copies bytes both ways until both sides are finished, one fails,
// nothing moves for idle, maxAge passes, the session is at its byte cap, the
// customer's credit runs out or ctx ends. A byte is counted only once it has
// been handed on: to the node for uploads, to the customer for downloads. So
// data a node invents after the customer has gone is never paid for.
func relay(ctx context.Context, client net.Conn, clientR io.Reader, stream net.Conn, m *meter, sess *relaySession, idle, maxAge time.Duration) (up, down uint64, reason string) {
	var lastActive atomic.Int64
	touch := func() { lastActive.Store(time.Now().UnixNano()) }
	touch()

	stop := make(chan struct{}) // closed when the connection is over
	pipe := func(dst net.Conn, src io.Reader, total *uint64) error {
		buf := make([]byte, 32*1024)
		for {
			nr, rerr := src.Read(buf)
			touch()
			for sent := 0; sent < nr; {
				n, err := m.reserve(stop, sess, nr-sent)
				if err != nil {
					return refused{err}
				}
				nw, err := dst.Write(buf[sent : sent+n])
				m.settle(sess, n, nw)
				*total += uint64(nw)
				if err != nil {
					return err
				}
				sent += nw
				touch()
			}
			if errors.Is(rerr, io.EOF) {
				// Pass the half-close on; the other direction may continue.
				if cw, ok := dst.(interface{ CloseWrite() error }); ok {
					return cw.CloseWrite()
				}
				return dst.Close() // a yamux stream: Close only ends our writes
			}
			if rerr != nil {
				return rerr
			}
		}
	}
	var wg sync.WaitGroup
	results := make(chan string, 2)
	run := func(dst net.Conn, src io.Reader, total *uint64, failed string) {
		defer wg.Done()
		var r refused
		switch err := pipe(dst, src, total); {
		case err == nil:
			results <- ""
		case errors.As(err, &r):
			results <- r.Error()
		default:
			results <- failed
		}
	}
	wg.Add(2)
	go run(stream, clientR, &up, "upload interrupted")
	go run(client, stream, &down, "download interrupted")

	check := time.NewTicker(min(idle/4, 5*time.Second))
	defer check.Stop()
	expired := time.NewTimer(maxAge)
	defer expired.Stop()
	for finished := 0; finished < 2 && reason == ""; {
		select {
		case reason = <-results:
			finished++
		case <-check.C:
			if time.Since(time.Unix(0, lastActive.Load())) > idle {
				reason = "idle timeout"
			}
		case <-expired.C:
			reason = "maximum connection age reached"
		case <-ctx.Done():
			reason = "gateway shutting down"
		}
	}
	// Unblock whichever copy is still running before reading the totals.
	close(stop)
	past := time.Unix(1, 0)
	client.SetDeadline(past)
	stream.SetDeadline(past)
	stream.Close()
	client.Close()
	wg.Wait()
	if reason == "" {
		reason = "completed"
	}
	return up, down, reason
}

// refused marks an error as our own decision to stop, not a failed copy.
type refused struct{ error }

// auditRecord is one line per customer connection, kept for abuse
// investigations. It never contains the API key.
type auditRecord struct {
	start                                           time.Time
	enterpriseID, nodeID, sessionID, target, result string
	up, down                                        uint64
}

func (a *auditRecord) log(l *slog.Logger) {
	l.Info("relay",
		"enterprise_id", a.enterpriseID, "node_id", a.nodeID, "session_id", a.sessionID,
		"target", a.target, "bytes_up", a.up, "bytes_down", a.down,
		"duration_ms", time.Since(a.start).Milliseconds(), "result", a.result)
}
