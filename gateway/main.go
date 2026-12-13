// Bandwidth-platform gateway — the enforcement + metering point of the
// whole system. Two rules this file exists to guarantee:
//
//  1. No bytes get relayed for a session the control plane hasn't
//     explicitly issued (which itself required enterprise KYB approval
//     and node eligibility — see control-plane/store.go CreateSession).
//  2. The byte count that gets paid out is the one THIS process measures,
//     never anything the client claims.
package main

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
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
	listenAddr      = flag.String("listen", envOr("GATEWAY_LISTEN_ADDR", ":9443"), "TLS relay listen address (env GATEWAY_LISTEN_ADDR)")
	healthAddr      = flag.String("health-listen", envOr("GATEWAY_HEALTH_ADDR", ":9090"), "plain-HTTP health endpoint address, empty to disable (env GATEWAY_HEALTH_ADDR)")
	certFile        = flag.String("cert", envOr("TLS_CERT_FILE", "gateway-cert.pem"), "TLS certificate (env TLS_CERT_FILE)")
	keyFile         = flag.String("key", envOr("TLS_KEY_FILE", "gateway-key.pem"), "TLS private key (env TLS_KEY_FILE)")
)

// Shared secret authenticating the gateway to the control plane as a
// trusted internal service — must match INTERNAL_SERVICE_KEY on the
// control plane. Without this, session validate/finalize calls are
// rejected with 401, matching the fail-closed posture the rest of this
// gateway already follows for an unvalidated session.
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

func doAuthedPost(url string, body []byte) (*http.Response, error) {
	req, err := http.NewRequest("POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+internalServiceKey)
	return controlPlaneClient.Do(req)
}

// Abuse bounds for the relay listener (Phase 2). All are env-configurable.
var (
	handshakeTimeout = envDuration("GATEWAY_HANDSHAKE_TIMEOUT", 10*time.Second)
	idleTimeout      = envDuration("GATEWAY_IDLE_TIMEOUT", 60*time.Second)
	maxSessionBytes  = envUint("GATEWAY_MAX_SESSION_BYTES", 10<<30) // 10 GiB
	maxConns         = int(envUint("GATEWAY_MAX_CONNS", 1000))
)

// maxFieldLen bounds the session id and token in the handshake, so a
// client cannot make the gateway allocate 64 KiB per connection for free.
const maxFieldLen = 512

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

// controlPlaneClient bounds every control-plane call; the default client
// has no timeout and could hang a relay goroutine forever.
var controlPlaneClient = &http.Client{Timeout: 10 * time.Second}

type countingConn struct {
	net.Conn
	bytesRead atomic.Uint64
}

func (c *countingConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 {
		c.bytesRead.Add(uint64(n))
	}
	return n, err
}

func main() {
	flag.Parse()
	checkConfig()

	cert, err := tls.LoadX509KeyPair(*certFile, *keyFile)
	if err != nil {
		log.Fatalf("failed to load TLS cert (run scripts/gen-cert.sh first): %v", err)
	}
	tlsConfig := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}

	listener, err := tls.Listen("tcp", *listenAddr, tlsConfig)
	if err != nil {
		log.Fatalf("listen failed: %v", err)
	}
	log.Printf("gateway listening on %s, control-plane at %s", *listenAddr, *controlPlaneURL)

	if *healthAddr != "" {
		go serveHealth(*healthAddr)
	}

	slots := make(chan struct{}, maxConns)
	for {
		conn, err := listener.Accept()
		if err != nil {
			log.Printf("accept error: %v", err)
			time.Sleep(50 * time.Millisecond)
			continue
		}
		select {
		case slots <- struct{}{}:
			go func() {
				defer func() { <-slots }()
				handleSession(conn)
			}()
		default:
			log.Printf("connection limit (%d) reached; refusing %s", maxConns, conn.RemoteAddr())
			conn.Close()
		}
	}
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

// wire framing for this demo: [2-byte len][session_id][2-byte len][token]
// then raw relay bytes until EOF. A production build carries this in the
// WireGuard/session-establishment handshake instead of an ad hoc prefix.
func readLenPrefixed(r io.Reader) (string, error) {
	var lenBuf [2]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return "", err
	}
	n := int(lenBuf[0])<<8 | int(lenBuf[1])
	if n == 0 || n > maxFieldLen {
		return "", fmt.Errorf("handshake field length %d out of range 1..%d", n, maxFieldLen)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return "", err
	}
	return string(buf), nil
}

func handleSession(conn net.Conn) {
	defer conn.Close()
	cc := &countingConn{Conn: conn}

	// The whole handshake (TLS + both fields) must finish within
	// handshakeTimeout, so idle or slow-loris connections are dropped.
	conn.SetDeadline(time.Now().Add(handshakeTimeout))
	sessionID, err := readLenPrefixed(cc)
	if err != nil {
		log.Printf("failed to read session id: %v", err)
		return
	}
	token, err := readLenPrefixed(cc)
	if err != nil {
		log.Printf("failed to read token: %v", err)
		return
	}
	conn.SetDeadline(time.Time{})

	if !validateSessionWithControlPlane(sessionID, token) {
		log.Printf("session %s REJECTED — invalid or unauthorized (no KYB / not eligible)", sessionID)
		return // refuse to relay a single byte for an unvalidated session
	}
	log.Printf("session %s validated — relaying begins", sessionID)

	handshakeBytes := cc.bytesRead.Load()
	relayed, reason := relayUntilDone(cc, idleTimeout, maxSessionBytes)
	confirmed := handshakeBytes + relayed
	log.Printf("session %s ended (%s) GATEWAY_CONFIRMED_BYTES=%d", sessionID, reason, confirmed)
	finalizeSessionWithControlPlane(sessionID, confirmed)
}

// relayUntilDone reads relay traffic until EOF, an error, idleTimeout with
// no data, or maxBytes. It returns the payload bytes counted (never more
// than maxBytes) and why it stopped. Bytes past the cap are never read, so
// they are never counted or credited.
func relayUntilDone(conn net.Conn, idle time.Duration, maxBytes uint64) (uint64, string) {
	buf := make([]byte, 32*1024)
	var total uint64
	for {
		if total >= maxBytes {
			return total, "session byte cap reached"
		}
		want := uint64(len(buf))
		if remaining := maxBytes - total; remaining < want {
			want = remaining
		}
		conn.SetReadDeadline(time.Now().Add(idle))
		n, err := conn.Read(buf[:want])
		total += uint64(n)
		var ne net.Error
		switch {
		case err == nil:
		case errors.Is(err, io.EOF):
			return total, "client closed"
		case errors.As(err, &ne) && ne.Timeout():
			return total, "idle timeout"
		default:
			return total, "read error: " + err.Error()
		}
	}
}

func validateSessionWithControlPlane(sessionID, token string) bool {
	body, _ := json.Marshal(map[string]string{"SessionID": sessionID, "Token": token})
	resp, err := doAuthedPost(*controlPlaneURL+"/v1/sessions/validate", body)
	if err != nil {
		log.Printf("control-plane validate call failed: %v", err)
		return false // fail closed, not open
	}
	defer resp.Body.Close()
	var out struct{ Valid bool }
	json.NewDecoder(resp.Body).Decode(&out)
	return out.Valid
}

// finalizeSessionWithControlPlane reports the gateway's own byte count.
// The control plane's finalize is idempotent (a replay returns 409 and
// credits nothing), so the gateway can safely retry transient failures
// instead of silently dropping a node's earnings.
func finalizeSessionWithControlPlane(sessionID string, gatewayConfirmedBytes uint64) bool {
	body, _ := json.Marshal(map[string]any{
		"SessionID":             sessionID,
		"GatewayConfirmedBytes": gatewayConfirmedBytes,
		"ClientReportedBytes":   gatewayConfirmedBytes, // demo client is honest; see rust-relay for the field's real purpose
	})
	backoff := 500 * time.Millisecond
	for attempt := 1; attempt <= finalizeAttempts; attempt++ {
		resp, err := doAuthedPost(*controlPlaneURL+"/v1/sessions/finalize", body)
		if err == nil {
			resp.Body.Close()
			switch {
			case resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusConflict:
				return true // finalized now, or already finalized by an earlier attempt
			case resp.StatusCode < 500:
				log.Printf("session %s finalize rejected with %d; not retrying", sessionID, resp.StatusCode)
				return false
			}
			err = fmt.Errorf("status %d", resp.StatusCode)
		}
		log.Printf("session %s finalize attempt %d/%d failed: %v", sessionID, attempt, finalizeAttempts, err)
		if attempt < finalizeAttempts {
			time.Sleep(backoff)
			backoff *= 2
		}
	}
	log.Printf("session %s FINALIZE FAILED after %d attempts — GATEWAY_CONFIRMED_BYTES=%d must be finalized manually", sessionID, finalizeAttempts, gatewayConfirmedBytes)
	return false
}

const finalizeAttempts = 5
