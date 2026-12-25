package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"
)

// controlPlane is the gateway's client for the control plane's internal
// API. Every call is bounded in time and fails closed.
type controlPlane struct {
	baseURL string
	key     string
	http    *http.Client
}

func newControlPlane(baseURL, key string) *controlPlane {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = 64 // every call goes to one host; the default of 2 reconnects constantly
	return &controlPlane{baseURL: baseURL, key: key, http: &http.Client{Timeout: 10 * time.Second, Transport: transport}}
}

// Refusals the caller must tell apart from an outage.
var (
	errUnauthorized = errors.New("not recognised")  // 401: unknown API key or bad node proof
	errForbidden    = errors.New("not approved")    // 403: customer not KYB-approved
	errIneligible   = errors.New("node ineligible") // 409: node banned or in a datacenter
)

func (c *controlPlane) do(method, path string, in, out any) (int, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.baseURL+path, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.key)
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return resp.StatusCode, fmt.Errorf("%s: status %d", path, resp.StatusCode)
	}
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return resp.StatusCode, fmt.Errorf("%s: %w", path, err)
		}
	}
	return resp.StatusCode, nil
}

// relayCall is do for the relay endpoints, whose refusals have fixed
// meanings. A 401 can also mean our own INTERNAL_SERVICE_KEY is wrong;
// either way the request is refused.
func (c *controlPlane) relayCall(path string, in, out any) error {
	status, err := c.do(http.MethodPost, path, in, out)
	switch status {
	case http.StatusUnauthorized:
		return errUnauthorized
	case http.StatusForbidden:
		return errForbidden
	case http.StatusConflict:
		return errIneligible
	}
	return err
}

// authenticateNode has the control plane verify a node's signature against
// its registered key. It returns the node's country, "" if unknown.
func (c *controlPlane) authenticateNode(nodeID string, challenge, certFingerprint, signature []byte) (string, error) {
	var out struct {
		Country string `json:"country"`
	}
	err := c.relayCall("/v1/internal/nodes/authenticate", map[string]any{
		"NodeID": nodeID, "Challenge": challenge, "CertFingerprint": certFingerprint, "Signature": signature,
	}, &out)
	return out.Country, err
}

// heartbeat reports connected nodes and returns those still eligible.
func (c *controlPlane) heartbeat(nodeIDs []string) ([]string, error) {
	var out struct {
		Eligible []string `json:"eligible"`
	}
	err := c.relayCall("/v1/internal/nodes/heartbeat", map[string]any{"NodeIDs": nodeIDs}, &out)
	return out.Eligible, err
}

func (c *controlPlane) authorize(apiKey string) (string, error) {
	var out struct {
		EnterpriseID string `json:"enterprise_id"`
	}
	err := c.relayCall("/v1/internal/relay/authorize", map[string]string{"APIKey": apiKey}, &out)
	if err == nil && out.EnterpriseID == "" {
		err = errors.New("authorize: empty enterprise id")
	}
	return out.EnterpriseID, err
}

func (c *controlPlane) openSession(apiKey, nodeID string) (string, error) {
	var out struct {
		SessionID string `json:"session_id"`
	}
	err := c.relayCall("/v1/internal/relay/sessions", map[string]string{"APIKey": apiKey, "NodeID": nodeID}, &out)
	if err == nil && out.SessionID == "" {
		err = errors.New("open session: empty session id")
	}
	return out.SessionID, err
}

func (c *controlPlane) deniedDomains() ([]string, error) {
	var out struct {
		DeniedDomains *[]string `json:"denied_domains"`
	}
	if _, err := c.do(http.MethodGet, "/v1/internal/egress-policy", nil, &out); err != nil {
		return nil, err
	}
	if out.DeniedDomains == nil {
		return nil, errors.New("egress policy: no denied_domains in response")
	}
	return *out.DeniedDomains, nil
}

const finalizeAttempts = 5

// finalize reports the gateway's own byte count. The control plane's
// finalize is idempotent (a replay returns 409 and credits nothing), so
// transient failures are retried instead of dropping a node's earnings.
func (c *controlPlane) finalize(ctx context.Context, sessionID string, confirmedBytes uint64) bool {
	body := map[string]any{
		"SessionID":             sessionID,
		"GatewayConfirmedBytes": confirmedBytes,
		// Nodes do not report a count of their own yet, so there is
		// nothing to compare against. This is a fraud signal only and is
		// never paid on.
		"ClientReportedBytes": confirmedBytes,
	}
	backoff := 500 * time.Millisecond
	for attempt := 1; attempt <= finalizeAttempts; attempt++ {
		status, err := c.do(http.MethodPost, "/v1/sessions/finalize", body, nil)
		switch {
		case err == nil || status == http.StatusConflict:
			return true // finalized now, or already finalized by an earlier attempt
		case status >= 400 && status < 500:
			log.Printf("session %s finalize rejected with %d; not retrying", sessionID, status)
			return false
		}
		log.Printf("session %s finalize attempt %d/%d failed: %v", sessionID, attempt, finalizeAttempts, err)
		if attempt == finalizeAttempts {
			break
		}
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
		}
		backoff *= 2
	}
	log.Printf("session %s FINALIZE FAILED after %d attempts — GATEWAY_CONFIRMED_BYTES=%d must be finalized manually", sessionID, finalizeAttempts, confirmedBytes)
	return false
}
