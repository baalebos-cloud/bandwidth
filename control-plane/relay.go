package main

import (
	"crypto/ed25519"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strings"

	"github.com/lib/pq"
)

// ---------------------------------------------------------------------
// Phase 3a: what the relay gateway needs from the control plane. Node
// tunnel authentication, customer authorization, session issuance and the
// egress denylist. Every endpoint here is internal-service or admin only.
// ---------------------------------------------------------------------

var (
	errNodeIneligible        = errors.New("node not eligible")
	errNodeAuth              = errors.New("node authentication failed")
	errUnknownAPIKey         = errors.New("invalid API key")
	errEnterpriseNotApproved = errors.New("enterprise client not approved")
)

// nodeAuthContext separates tunnel-login signatures from anything else a
// device key might ever sign.
const nodeAuthContext = "bandwidth-node-auth-v1\x00"

const (
	challengeLen   = 32
	fingerprintLen = 32 // SHA-256 of the gateway's TLS leaf certificate (DER)
)

// nodeAuthMessage is what a node signs to open a tunnel. The challenge
// makes each proof single-use. The certificate fingerprint is the one the
// node saw, so a proof captured by an impostor gateway (which has another
// certificate) is worthless at the real one.
func nodeAuthMessage(challenge, certFingerprint []byte, nodeID string) []byte {
	msg := []byte(nodeAuthContext)
	msg = append(msg, challenge...)
	msg = append(msg, certFingerprint...)
	return append(msg, nodeID...)
}

func validPublicKey(b64 string) bool {
	key, err := base64.StdEncoding.DecodeString(b64)
	return err == nil && len(key) == ed25519.PublicKeySize
}

// nodeEligible is the single definition of which nodes may carry traffic.
func nodeEligible(isDatacenter bool, status string) error {
	if isDatacenter {
		return fmt.Errorf("%w: datacenter ASN, not eligible to earn", errNodeIneligible)
	}
	if status == "banned" {
		return fmt.Errorf("%w: node is banned", errNodeIneligible)
	}
	return nil
}

// AuthenticateNode verifies a node's tunnel login against the public key
// it registered. A node's first valid proof moves it from
// pending_verification to active: its key is then known to work. Returns
// the node's country code ("" if unknown).
func (s *Store) AuthenticateNode(nodeID string, challenge, certFingerprint, signature []byte) (string, error) {
	var publicKey, status string
	var isDatacenter bool
	var country sql.NullString
	err := s.db.QueryRow(
		`SELECT public_key, status, is_datacenter_asn, country_code FROM nodes WHERE id = $1`, nodeID).
		Scan(&publicKey, &status, &isDatacenter, &country)
	var pqErr *pq.Error
	if errors.Is(err, sql.ErrNoRows) || (errors.As(err, &pqErr) && pqErr.Code == "22P02") { // 22P02: not a UUID
		return "", errNodeAuth
	}
	if err != nil {
		return "", err
	}
	key, err := base64.StdEncoding.DecodeString(publicKey)
	if err != nil || len(key) != ed25519.PublicKeySize { // includes 'unspecified'
		return "", errNodeAuth
	}
	if !ed25519.Verify(key, nodeAuthMessage(challenge, certFingerprint, nodeID), signature) {
		return "", errNodeAuth
	}
	if err := nodeEligible(isDatacenter, status); err != nil {
		return "", err
	}
	if _, err := s.db.Exec(
		`UPDATE nodes SET last_heartbeat_at = now(),
		        status = CASE WHEN status = 'pending_verification' THEN 'active' ELSE status END
		  WHERE id = $1`, nodeID); err != nil {
		return "", err
	}
	return strings.TrimSpace(country.String), nil
}

// HeartbeatNodes records that these nodes are connected and returns the
// ones still allowed to be, so a ban reaches a tunnel that is already open.
func (s *Store) HeartbeatNodes(nodeIDs []string) ([]string, error) {
	rows, err := s.db.Query(
		`UPDATE nodes SET last_heartbeat_at = now()
		  WHERE id = ANY($1::uuid[]) AND status <> 'banned' AND NOT is_datacenter_asn
		  RETURNING id`, pq.Array(nodeIDs))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	eligible := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		eligible = append(eligible, id)
	}
	return eligible, rows.Err()
}

// AuthorizeEnterprise resolves an API key to an approved enterprise.
func (s *Store) AuthorizeEnterprise(apiKey string) (string, error) {
	var id, kybStatus string
	err := s.db.QueryRow(
		`SELECT id, kyb_status FROM enterprise_clients WHERE api_key_hash = $1`, hashAPIKey(apiKey)).Scan(&id, &kybStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errUnknownAPIKey
	}
	if err != nil {
		return "", err
	}
	if kybStatus != "approved" {
		return "", fmt.Errorf("%w (kyb_status=%s)", errEnterpriseNotApproved, kybStatus)
	}
	return id, nil
}

// OpenRelaySession issues a session through CreateSession (still the one
// KYB and node gate) and claims it for the calling gateway in one step. The
// gateway must hold a lease for the customer, so one that doesn't check
// credit, such as a version from before metering, can't relay for anyone.
func (s *Store) OpenRelaySession(gatewayID, apiKey, nodeID string) (string, error) {
	enterpriseID, err := s.AuthorizeEnterprise(apiKey)
	if err != nil {
		return "", err
	}
	var leased bool
	if err := s.db.QueryRow(
		`SELECT EXISTS (SELECT 1 FROM credit_leases WHERE enterprise_client_id = $1 AND gateway_id = $2 AND expires_at > now())`,
		enterpriseID, gatewayID).Scan(&leased); err != nil {
		return "", err
	}
	if !leased {
		return "", errNoLease
	}
	sess, err := s.CreateSession(nodeID, enterpriseID)
	if err != nil {
		return "", err
	}
	if !s.ClaimSession(sess.SessionID, sess.RawToken()) {
		return "", errors.New("could not claim the new session")
	}
	return sess.SessionID, nil
}

type DeniedDomain struct{ Domain, Reason string }

func (s *Store) ListDeniedDomains() ([]DeniedDomain, error) {
	rows, err := s.db.Query(`SELECT domain, reason FROM egress_denied_domains ORDER BY domain`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DeniedDomain{}
	for rows.Next() {
		var d DeniedDomain
		if err := rows.Scan(&d.Domain, &d.Reason); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) AddDeniedDomain(domain, reason string) error {
	_, err := s.db.Exec(
		`INSERT INTO egress_denied_domains (domain, reason) VALUES ($1, $2)
		 ON CONFLICT (domain) DO UPDATE SET reason = EXCLUDED.reason`, domain, reason)
	return err
}

func (s *Store) RemoveDeniedDomain(domain string) (bool, error) {
	res, err := s.db.Exec(`DELETE FROM egress_denied_domains WHERE domain = $1`, domain)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

var domainPattern = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)*[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// normalizeDomain accepts "Example.com", "example.com." and
// "*.example.com" as the same entry. Internationalised names must be given
// in their punycode (xn--) form.
func normalizeDomain(raw string) (string, error) {
	d := strings.ToLower(strings.TrimSpace(raw))
	d = strings.TrimSuffix(strings.TrimPrefix(d, "*."), ".")
	if len(d) > 253 || !domainPattern.MatchString(d) {
		return "", errors.New("Domain must be a valid host name, e.g. example.com")
	}
	return d, nil
}

// ---------------------------------------------------------------------
// Handlers
// ---------------------------------------------------------------------

// writeRelayError maps the relay errors to statuses the gateway relies on:
// 401 unknown key or bad node proof, 403 customer not approved, 409 node
// not eligible, 500 for anything the gateway should treat as an outage.
func writeRelayError(w http.ResponseWriter, what string, err error) {
	switch {
	case errors.Is(err, errUnknownAPIKey), errors.Is(err, errNodeAuth):
		writeJSON(w, 401, map[string]string{"error": err.Error()})
	case errors.Is(err, errEnterpriseNotApproved):
		writeJSON(w, 403, map[string]string{"error": err.Error()})
	case errors.Is(err, errNoLease):
		writeJSON(w, 402, map[string]string{"error": err.Error()})
	case errors.Is(err, errNodeIneligible):
		writeJSON(w, 409, map[string]string{"error": err.Error()})
	default:
		log.Printf("%s failed: %v", what, err)
		writeJSON(w, 500, map[string]string{"error": what + " failed"})
	}
}

func handleAuthenticateNode(w http.ResponseWriter, r *http.Request) {
	var req struct {
		NodeID                                string
		Challenge, CertFingerprint, Signature []byte // base64 in JSON
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	if len(req.Challenge) != challengeLen || len(req.CertFingerprint) != fingerprintLen {
		writeJSON(w, 400, map[string]string{"error": "Challenge and CertFingerprint must be 32 bytes each"})
		return
	}
	country, err := store.AuthenticateNode(req.NodeID, req.Challenge, req.CertFingerprint, req.Signature)
	if err != nil {
		writeRelayError(w, "node authentication", err)
		return
	}
	writeJSON(w, 200, map[string]string{"node_id": req.NodeID, "country": country})
}

func handleNodeHeartbeat(w http.ResponseWriter, r *http.Request) {
	var req struct{ NodeIDs []string }
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	eligible, err := store.HeartbeatNodes(req.NodeIDs)
	if err != nil {
		writeRelayError(w, "node heartbeat", err)
		return
	}
	writeJSON(w, 200, map[string][]string{"eligible": eligible})
}

func handleRelayAuthorize(w http.ResponseWriter, r *http.Request) {
	var req struct{ APIKey string }
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	id, err := store.AuthorizeEnterprise(req.APIKey)
	if err != nil {
		writeRelayError(w, "authorization", err)
		return
	}
	writeJSON(w, 200, map[string]string{"enterprise_id": id})
}

func handleOpenRelaySession(w http.ResponseWriter, r *http.Request) {
	var req struct{ GatewayID, APIKey, NodeID string }
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	id, err := store.OpenRelaySession(req.GatewayID, req.APIKey, req.NodeID)
	if err != nil {
		writeRelayError(w, "session creation", err)
		return
	}
	writeJSON(w, 201, map[string]string{"session_id": id})
}

func handleEgressPolicy(w http.ResponseWriter, r *http.Request) {
	list, err := store.ListDeniedDomains()
	if err != nil {
		writeRelayError(w, "egress policy", err)
		return
	}
	domains := make([]string, len(list))
	for i, d := range list {
		domains[i] = d.Domain
	}
	writeJSON(w, 200, map[string][]string{"denied_domains": domains})
}

func handleListDeniedDomains(w http.ResponseWriter, r *http.Request) {
	list, err := store.ListDeniedDomains()
	if err != nil {
		writeRelayError(w, "listing the denylist", err)
		return
	}
	writeJSON(w, 200, list)
}

func decodeDomain(w http.ResponseWriter, r *http.Request) (domain, reason string, ok bool) {
	var req struct{ Domain, Reason string }
	err := decodeJSON(r, &req)
	if err == nil {
		domain, err = normalizeDomain(req.Domain)
	}
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return "", "", false
	}
	return domain, req.Reason, true
}

func handleAddDeniedDomain(w http.ResponseWriter, r *http.Request) {
	domain, reason, ok := decodeDomain(w, r)
	if !ok {
		return
	}
	if err := store.AddDeniedDomain(domain, reason); err != nil {
		writeRelayError(w, "denylist update", err)
		return
	}
	writeJSON(w, 200, map[string]string{"status": "denied", "domain": domain})
}

func handleRemoveDeniedDomain(w http.ResponseWriter, r *http.Request) {
	domain, _, ok := decodeDomain(w, r)
	if !ok {
		return
	}
	removed, err := store.RemoveDeniedDomain(domain)
	if err != nil {
		writeRelayError(w, "denylist update", err)
		return
	}
	if !removed {
		writeJSON(w, 404, map[string]string{"error": "domain is not on the denylist"})
		return
	}
	writeJSON(w, 200, map[string]string{"status": "removed", "domain": domain})
}
