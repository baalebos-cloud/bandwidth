package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

func (c *controlPlane) openSession(gatewayID, apiKey, nodeID string) (string, error) {
	var out struct {
		SessionID string `json:"session_id"`
	}
	err := c.relayCall("/v1/internal/relay/sessions", map[string]string{"GatewayID": gatewayID, "APIKey": apiKey, "NodeID": nodeID}, &out)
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

type usageReport struct {
	GatewayID string
	Sessions  []sessionTotal
	Leases    []string // customers to grant a new lease
	Release   bool     // hand back everything unused
}

type lease struct {
	RemainingBytes int64  `json:"remaining_bytes"`
	Full           bool   `json:"full"`
	ValidSeconds   int    `json:"valid_seconds"`
	Refusal        string `json:"refusal"`
}

// reportUsage is the metering call. Repeating it is always safe.
func (c *controlPlane) reportUsage(r usageReport) (map[string]lease, error) {
	var out struct {
		Leases map[string]lease `json:"leases"`
	}
	_, err := c.do(http.MethodPost, "/v1/internal/relay/usage", r, &out)
	return out.Leases, err
}
