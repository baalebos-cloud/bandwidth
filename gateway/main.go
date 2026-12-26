// Bandwidth-platform gateway: the relay and metering point of the system.
//
// Customers connect to a standard HTTPS proxy (ingress.go). Their traffic
// leaves the internet side through a node, reached over the tunnel that
// node keeps open to the gateway (tunnel.go). Two rules this program
// exists to guarantee:
//
//  1. No bytes get relayed for a session the control plane hasn't
//     explicitly issued (which itself required enterprise KYB approval
//     and node eligibility; see control-plane/store.go CreateSession).
//  2. The byte count that gets charged and paid out is the one THIS process
//     measures on traffic a customer asked for, never anything a node
//     claims or sends on its own, and never more than the customer has
//     credit for (meter.go).
package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"flag"
	"log"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// Configuration: environment variables (as listed in .env.example), each
// overridable by a flag for ad hoc local runs.
var (
	controlPlaneURL = flag.String("control-plane", envOr("CONTROL_PLANE_URL", "http://127.0.0.1:8080"), "control plane base URL (env CONTROL_PLANE_URL)")
	listenAddr      = flag.String("listen", envOr("GATEWAY_LISTEN_ADDR", ":9443"), "node tunnel listen address, TLS (env GATEWAY_LISTEN_ADDR)")
	ingressAddr     = flag.String("ingress-listen", envOr("GATEWAY_INGRESS_ADDR", ":8443"), "customer HTTPS proxy listen address (env GATEWAY_INGRESS_ADDR)")
	healthAddr      = flag.String("health-listen", envOr("GATEWAY_HEALTH_ADDR", ":9090"), "plain-HTTP health endpoint address, empty to disable (env GATEWAY_HEALTH_ADDR)")
	certFile        = flag.String("cert", envOr("TLS_CERT_FILE", "gateway-cert.pem"), "TLS certificate (env TLS_CERT_FILE)")
	keyFile         = flag.String("key", envOr("TLS_KEY_FILE", "gateway-key.pem"), "TLS private key (env TLS_KEY_FILE)")
)

// Shared secret authenticating the gateway to the control plane as a
// trusted internal service — must match INTERNAL_SERVICE_KEY on the
// control plane. Without it every control-plane call is
// rejected with 401, so no node can connect and nothing is relayed.
var internalServiceKey = os.Getenv("INTERNAL_SERVICE_KEY")

const minSecretLen = 32

// checkConfig mirrors the control plane's startup guard: outside
// APP_ENV=dev (default "production") the gateway refuses to start with a
// missing, demo or short INTERNAL_SERVICE_KEY. In dev it keeps the old
// demo fallback and warning.
func checkConfig() {
	if envOr("APP_ENV", "production") == "dev" {
		if internalServiceKey == "" {
			internalServiceKey = "DEMO-ONLY-INSECURE-INTERNAL-KEY-CHANGE-ME"
			log.Println("WARNING: INTERNAL_SERVICE_KEY not set — using the control-plane's own hardcoded demo default. Set this before deploying beyond localhost.")
		}
		return
	}
	switch {
	case internalServiceKey == "":
		log.Fatal("FATAL: INTERNAL_SERVICE_KEY is not set (set APP_ENV=dev for local demo use only)")
	case strings.HasPrefix(internalServiceKey, "DEMO-ONLY-INSECURE"):
		log.Fatal("FATAL: INTERNAL_SERVICE_KEY is still the hardcoded demo value")
	case len(internalServiceKey) < minSecretLen:
		log.Fatalf("FATAL: INTERNAL_SERVICE_KEY is shorter than %d characters", minSecretLen)
	}
}

// Limits and timeouts, all env-configurable.
var (
	handshakeTimeout  = envDuration("GATEWAY_HANDSHAKE_TIMEOUT", 10*time.Second)
	dialTimeout       = envDuration("GATEWAY_DIAL_TIMEOUT", 20*time.Second)
	idleTimeout       = envDuration("GATEWAY_IDLE_TIMEOUT", 60*time.Second)
	maxStreamAge      = envDuration("GATEWAY_MAX_STREAM_AGE", time.Hour)
	sessionLinger     = envDuration("GATEWAY_SESSION_LINGER", 60*time.Second)
	sessionMaxAge     = envDuration("GATEWAY_SESSION_MAX_AGE", 30*time.Minute)
	authCacheTTL      = envDuration("GATEWAY_AUTH_CACHE_TTL", 30*time.Second)
	reportInterval    = envDuration("GATEWAY_REPORT_INTERVAL", 10*time.Second)
	syncInterval      = envDuration("GATEWAY_SYNC_INTERVAL", 30*time.Second)
	maxSessionBytes   = envUint("GATEWAY_MAX_SESSION_BYTES", 10<<30) // 10 GiB
	maxConns          = int(envUint("GATEWAY_MAX_CONNS", 1000))      // customer connections
	maxNodes          = int(envUint("GATEWAY_MAX_NODES", 10_000))
	streamWindow      = envUint("GATEWAY_STREAM_WINDOW", 1<<20)
	maxStreamsPerNode = int(envUint("GATEWAY_MAX_STREAMS_PER_NODE", 100))
	allowedPorts      = envPorts("GATEWAY_ALLOWED_PORTS", "80,443")
)

// maxTunnelStreams is below yamux's backlog of 256 unacknowledged streams,
// past which opening one would block.
const maxTunnelStreams = 200

// A crash loses up to one interval of unreported traffic, and the control
// plane closes sessions it hasn't heard about for 10 minutes.
const maxReportInterval = time.Minute

// The stream window is how much a node may send on one connection before the
// customer has taken it, so it caps download speed at window / round trip.
// It is also how much memory one slow customer connection can hold.
const (
	minStreamWindow = 256 << 10 // yamux refuses less
	maxStreamWindow = 16 << 20
)

func envPorts(name, def string) map[uint16]bool {
	ports := map[uint16]bool{}
	for _, p := range strings.Split(envOr(name, def), ",") {
		n, err := strconv.ParseUint(strings.TrimSpace(p), 10, 16)
		if err != nil || n == 0 {
			log.Fatalf("%s must be a comma-separated list of ports, got %q", name, p)
		}
		ports[uint16(n)] = true
	}
	return ports
}

func envDuration(name string, def time.Duration) time.Duration {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		log.Fatalf("%s must be a positive duration such as 30s, got %q", name, v)
	}
	return d
}

func envUint(name string, def uint64) uint64 {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil || n == 0 {
		log.Fatalf("%s must be a positive integer, got %q", name, v)
	}
	return n
}

// limitListener refuses connections beyond a fixed number of open ones,
// rather than letting them queue.
type limitListener struct {
	net.Listener
	slots chan struct{}
}

func newLimitListener(l net.Listener, n int) *limitListener {
	return &limitListener{l, make(chan struct{}, n)}
}

func (l *limitListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		select {
		case l.slots <- struct{}{}:
			return &limitedConn{Conn: conn, release: func() { <-l.slots }}, nil
		default:
			log.Printf("connection limit (%d) reached on %s; refusing %s", cap(l.slots), l.Addr(), conn.RemoteAddr())
			conn.Close()
		}
	}
}

type limitedConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *limitedConn) Close() error {
	c.once.Do(c.release)
	return c.Conn.Close()
}

func mustListen(addr string, maxOpen int) net.Listener {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatalf("listen on %s failed: %v", addr, err)
	}
	return newLimitListener(l, maxOpen)
}

func main() {
	flag.Parse()
	checkConfig()
	if maxStreamsPerNode > maxTunnelStreams {
		log.Fatalf("GATEWAY_MAX_STREAMS_PER_NODE must be at most %d", maxTunnelStreams)
	}
	if streamWindow < minStreamWindow || streamWindow > maxStreamWindow {
		log.Fatalf("GATEWAY_STREAM_WINDOW must be between %d and %d bytes", minStreamWindow, maxStreamWindow)
	}
	if reportInterval > maxReportInterval {
		log.Fatalf("GATEWAY_REPORT_INTERVAL must be at most %v", maxReportInterval)
	}
	if maxSessionBytes > math.MaxInt64 {
		log.Fatal("GATEWAY_MAX_SESSION_BYTES is too large")
	}
	cert, err := tls.LoadX509KeyPair(*certFile, *keyFile)
	if err != nil {
		log.Fatalf("failed to load TLS cert (run scripts/gen-cert.sh first): %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	cp := newControlPlane(*controlPlaneURL, internalServiceKey)
	reg := newRegistry(cp, maxStreamsPerNode)
	go reg.maintain(ctx, syncInterval)

	fingerprint := sha256.Sum256(cert.Certificate[0])
	tunnels := &tunnelServer{reg: reg, certFingerprint: fingerprint[:], handshakeTimeout: handshakeTimeout, maxStreamAge: maxStreamAge, streamWindow: uint32(streamWindow)}
	tunnelListener := tls.NewListener(mustListen(*listenAddr, maxNodes), &tls.Config{
		Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13,
	})
	go tunnels.serve(tunnelListener)

	meter := newMeter(cp, reportInterval)
	go meter.run(context.Background()) // until the process ends: shutdown needs it
	sessions := newSessionManager(cp, meter, sessionLinger, sessionMaxAge, int64(maxSessionBytes))
	proxy := &http.Server{
		Handler: &ingress{
			cp: cp, reg: reg, sessions: sessions, meter: meter, auth: newAuthCache(cp, authCacheTTL),
			audit:        slog.New(slog.NewJSONHandler(os.Stdout, nil)),
			allowedPorts: allowedPorts, dialTimeout: dialTimeout, idleTimeout: idleTimeout, maxStreamAge: maxStreamAge,
			ctx: ctx,
		},
		ReadHeaderTimeout: handshakeTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    16 << 10,
	}
	ingressListener := tls.NewListener(mustListen(*ingressAddr, maxConns), &tls.Config{
		// HTTP/1.1 only: CONNECT takes over the whole connection.
		Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"},
	})
	go func() {
		if err := proxy.Serve(ingressListener); err != http.ErrServerClosed {
			log.Fatalf("customer proxy stopped: %v", err)
		}
	}()

	if *healthAddr != "" {
		go serveHealth(*healthAddr)
	}
	log.Printf("gateway up: node tunnels on %s, customer proxy on %s, control-plane at %s", *listenAddr, *ingressAddr, *controlPlaneURL)

	<-ctx.Done()
	stop() // a second signal kills the process immediately
	log.Print("shutting down: reporting open sessions")
	tunnelListener.Close()
	proxy.Close()
	sessions.shutdown(25 * time.Second)
}

// serveHealth exposes a plain-HTTP liveness endpoint on a separate port
// (never the TLS relay port), for container orchestrators and load
// balancers. It reports only that the process is up and accepting.
func serveHealth(addr string) {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"ok"}`))
	})
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	log.Printf("gateway health endpoint on %s/healthz", addr)
	if err := srv.ListenAndServe(); err != nil {
		log.Printf("health endpoint stopped: %v", err)
	}
}
