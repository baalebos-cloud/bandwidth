package main

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gateway/egress"
	"gateway/relayproto"

	"github.com/hashicorp/yamux"
)

// ---------------------------------------------------------------------
// Node side: accepting and authenticating tunnels, and choosing a node
// for each customer connection.
// ---------------------------------------------------------------------

type node struct {
	id      string
	country string
	sess    *yamux.Session
	active  int // relayed connections; guarded by registry.mu

	ctrlMu sync.Mutex
	ctrl   net.Conn
}

func (n *node) send(msg relayproto.ControlMessage) error {
	n.ctrlMu.Lock()
	defer n.ctrlMu.Unlock()
	n.ctrl.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return relayproto.WriteFrame(n.ctrl, msg)
}

func (n *node) sendPolicy(p *egress.Policy) error {
	return n.send(relayproto.ControlMessage{Type: relayproto.TypePolicy, DeniedDomains: p.DeniedDomains()})
}

// dial asks the node to connect to host:port. A relayproto code other than
// "" means the node answered but did not connect; err means the tunnel
// itself failed.
func (n *node) dial(host string, port uint16, timeout time.Duration) (net.Conn, string, error) {
	stream, err := n.sess.OpenStream()
	if err != nil {
		return nil, "", err
	}
	stream.SetDeadline(time.Now().Add(timeout))
	var resp relayproto.DialResponse
	if err = relayproto.WriteFrame(stream, relayproto.DialRequest{Host: host, Port: port}); err == nil {
		err = relayproto.ReadFrame(stream, relayproto.MaxNodeFrame, &resp)
	}
	if err != nil || resp.Code != "" {
		stream.Close()
		return nil, resp.Code, err
	}
	stream.SetDeadline(time.Time{})
	return stream, "", nil
}

const (
	stickyTTL     = 10 * time.Minute
	maxStickyKeys = 100_000
)

type stickyEntry struct {
	nodeID  string
	expires time.Time
}

type registry struct {
	cp         *controlPlane
	maxStreams int // relayed connections per node

	mu     sync.Mutex
	nodes  map[string]*node
	sticky map[string]stickyEntry

	policy atomic.Pointer[egress.Policy] // nil until first loaded
}

func newRegistry(cp *controlPlane, maxStreams int) *registry {
	return &registry{cp: cp, maxStreams: maxStreams, nodes: map[string]*node{}, sticky: map[string]stickyEntry{}}
}

// add makes a node available. A node that reconnects before its old tunnel
// has timed out replaces it.
func (r *registry) add(n *node) {
	r.mu.Lock()
	old := r.nodes[n.id]
	r.nodes[n.id] = n
	r.mu.Unlock()
	if old != nil {
		old.sess.Close()
	}
}

func (r *registry) remove(n *node) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.nodes[n.id] == n {
		delete(r.nodes, n.id)
	}
}

func (r *registry) all() []*node {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*node, 0, len(r.nodes))
	for _, n := range r.nodes {
		out = append(out, n)
	}
	return out
}

// pick reserves a slot on a node: the one this sticky key used last if it
// is still usable, otherwise the least busy match (ties broken at random).
// A node whose country is unknown never matches a country request. Returns
// nil if there is no match. The caller must call done(n) afterwards.
func (r *registry) pick(country, stickyKey string, exclude []*node) *node {
	r.mu.Lock()
	defer r.mu.Unlock()
	usable := func(n *node) bool {
		return n != nil && n.active < r.maxStreams && !n.sess.IsClosed() &&
			(country == "" || strings.EqualFold(n.country, country)) && !slices.Contains(exclude, n)
	}
	var best *node
	now := time.Now()
	if e, ok := r.sticky[stickyKey]; ok && stickyKey != "" && now.Before(e.expires) && usable(r.nodes[e.nodeID]) {
		best = r.nodes[e.nodeID]
	}
	if best == nil {
		ties := int64(0)
		for _, n := range r.nodes {
			switch {
			case !usable(n) || (best != nil && n.active > best.active):
				continue
			case best == nil || n.active < best.active:
				best, ties = n, 1
			default:
				ties++
				if k, err := rand.Int(rand.Reader, big.NewInt(ties)); err == nil && k.Sign() == 0 {
					best = n
				}
			}
		}
	}
	if best == nil {
		return nil
	}
	best.active++
	if _, known := r.sticky[stickyKey]; stickyKey != "" && (known || len(r.sticky) < maxStickyKeys) {
		r.sticky[stickyKey] = stickyEntry{best.id, now.Add(stickyTTL)}
	}
	return best
}

func (r *registry) done(n *node) {
	r.mu.Lock()
	n.active--
	r.mu.Unlock()
}

// refreshPolicy loads the denylist and pushes it to every node if it
// changed. If the control plane is unreachable the last known list stays
// in force; until a first list is loaded no traffic is relayed at all.
func (r *registry) refreshPolicy() {
	denied, err := r.cp.deniedDomains()
	if err != nil {
		log.Printf("egress policy refresh failed: %v", err)
		return
	}
	if old := r.policy.Load(); old != nil && slices.Equal(old.DeniedDomains(), denied) {
		return
	}
	p := egress.NewPolicy(denied)
	r.policy.Store(p)
	log.Printf("egress policy loaded: %d denied domains", len(denied))
	for _, n := range r.all() {
		go func() {
			if err := n.sendPolicy(p); err != nil {
				n.sess.Close() // it will reconnect and get the current policy
			}
		}()
	}
}

const heartbeatBatch = 500

// checkNodes reports connected nodes to the control plane and disconnects
// any it no longer allows, e.g. because they were banned.
func (r *registry) checkNodes() {
	nodes := r.all()
	for len(nodes) > 0 {
		batch := nodes[:min(heartbeatBatch, len(nodes))]
		nodes = nodes[len(batch):]
		ids := make([]string, len(batch))
		for i, n := range batch {
			ids[i] = n.id
		}
		eligible, err := r.cp.heartbeat(ids)
		if err != nil {
			log.Printf("node heartbeat failed: %v", err)
			return
		}
		for _, n := range batch {
			if !slices.Contains(eligible, n.id) {
				log.Printf("node %s is no longer eligible; disconnecting", n.id)
				n.sess.Close()
			}
		}
	}
}

func (r *registry) purgeSticky() {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	for k, e := range r.sticky {
		if now.After(e.expires) {
			delete(r.sticky, k)
		}
	}
}

// maintain runs the periodic jobs until ctx ends. The first policy load is
// retried every second, so a gateway that starts before the control plane
// is ready as soon as the control plane is.
func (r *registry) maintain(ctx context.Context, every time.Duration) {
	for r.refreshPolicy(); r.policy.Load() == nil; r.refreshPolicy() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.refreshPolicy()
			r.checkNodes()
			r.purgeSticky()
		}
	}
}

type tunnelServer struct {
	reg              *registry
	certFingerprint  []byte
	handshakeTimeout time.Duration
	maxStreamAge     time.Duration
}

func (t *tunnelServer) serve(l net.Listener) error {
	for {
		conn, err := l.Accept()
		if errors.Is(err, net.ErrClosed) {
			return err
		}
		if err != nil {
			log.Printf("tunnel accept error: %v", err)
			time.Sleep(50 * time.Millisecond)
			continue
		}
		go func() {
			defer conn.Close()
			if err := t.handle(conn); err != nil {
				log.Printf("tunnel from %s: %v", conn.RemoteAddr(), err)
			}
		}()
	}
}

// handle runs one tunnel until it ends. Nothing a node sends here is ever
// counted or credited: bytes are only counted on streams the gateway
// opened for a customer (see ingress.go).
func (t *tunnelServer) handle(conn net.Conn) error {
	// TLS, yamux and authentication must all finish within the timeout.
	loginTimer := time.AfterFunc(t.handshakeTimeout, func() { conn.Close() })
	defer loginTimer.Stop()
	if tc, ok := conn.(*tls.Conn); ok {
		if err := tc.Handshake(); err != nil {
			return fmt.Errorf("TLS handshake: %w", err)
		}
	}
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	// A half-closed connection is legitimate for as long as a connection
	// may live; ingress.go ends abandoned ones much earlier.
	cfg.StreamCloseTimeout = t.maxStreamAge
	sess, err := yamux.Server(conn, cfg)
	if err != nil {
		return err
	}
	defer sess.Close()
	ctrl, err := sess.AcceptStream()
	if err != nil {
		return fmt.Errorf("no control stream: %w", err)
	}
	go func() {
		if _, err := sess.AcceptStream(); err == nil {
			log.Printf("tunnel from %s: node opened a second stream; disconnecting", conn.RemoteAddr())
			sess.Close()
		}
	}()

	n, err := t.login(sess, ctrl)
	if err != nil {
		return err
	}
	if !loginTimer.Stop() {
		return errors.New("login timed out")
	}
	policy := t.reg.policy.Load()
	if policy == nil {
		return errors.New("no egress policy loaded yet; refusing nodes")
	}
	if err := n.sendPolicy(policy); err != nil {
		return err
	}
	t.reg.add(n)
	defer t.reg.remove(n)
	if p := t.reg.policy.Load(); p != policy { // changed while we were joining
		if err := n.sendPolicy(p); err != nil {
			return err
		}
	}
	log.Printf("node %s connected", n.id)
	defer log.Printf("node %s disconnected", n.id)
	for {
		ctrl.SetReadDeadline(time.Now().Add(3 * relayproto.HeartbeatInterval))
		var msg relayproto.ControlMessage
		if err := relayproto.ReadFrame(ctrl, relayproto.MaxNodeFrame, &msg); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("node %s: %w", n.id, err)
		}
		if msg.Type != relayproto.TypeHeartbeat {
			return fmt.Errorf("node %s sent unexpected %q", n.id, msg.Type)
		}
	}
}

func (t *tunnelServer) login(sess *yamux.Session, ctrl net.Conn) (*node, error) {
	var hello, auth relayproto.ControlMessage
	if err := relayproto.ReadFrame(ctrl, relayproto.MaxNodeFrame, &hello); err != nil {
		return nil, fmt.Errorf("reading hello: %w", err)
	}
	n := &node{id: hello.NodeID, sess: sess, ctrl: ctrl}
	refuse := func(public string, err error) (*node, error) {
		n.send(relayproto.ControlMessage{Type: relayproto.TypeError, Error: public})
		// Let the node read the reason before the connection closes.
		ctrl.SetReadDeadline(time.Now().Add(time.Second))
		io.Copy(io.Discard, io.LimitReader(ctrl, relayproto.MaxNodeFrame))
		return nil, err
	}
	if hello.Type != relayproto.TypeHello || hello.Version != relayproto.Version {
		return refuse("unsupported protocol version", fmt.Errorf("unsupported hello %q version %d", hello.Type, hello.Version))
	}
	challenge := make([]byte, 32)
	if _, err := rand.Read(challenge); err != nil {
		return nil, err
	}
	if err := n.send(relayproto.ControlMessage{Type: relayproto.TypeChallenge, Challenge: challenge}); err != nil {
		return nil, err
	}
	if err := relayproto.ReadFrame(ctrl, relayproto.MaxNodeFrame, &auth); err != nil {
		return nil, fmt.Errorf("reading auth: %w", err)
	}
	country, err := t.reg.cp.authenticateNode(hello.NodeID, challenge, t.certFingerprint, auth.Signature)
	switch {
	case errors.Is(err, errUnauthorized):
		return refuse("authentication failed", fmt.Errorf("node %q failed authentication", hello.NodeID))
	case errors.Is(err, errIneligible):
		return refuse("node not eligible", fmt.Errorf("node %q refused: not eligible", hello.NodeID))
	case err != nil:
		return refuse("temporarily unavailable", fmt.Errorf("could not authenticate node %q: %w", hello.NodeID, err))
	}
	n.country = country
	return n, n.send(relayproto.ControlMessage{Type: relayproto.TypeAuthOK})
}
