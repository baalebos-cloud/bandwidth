package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"time"

	_ "github.com/lib/pq"
)

// This is the persistent replacement for the earlier in-memory Store.
// Every method keeps the same name and behavior contract as before —
// main.go is unchanged — but state now survives process restarts, which
// the in-memory version explicitly could not do. The core guarantees are
// unchanged: the ledger is append-only (no UPDATE ever touches a balance),
// and CreateSession is still the single KYB/eligibility enforcement point.

type User struct {
	ID          string
	PhoneNumber string
	CountryCode string
	Status      string
}

type Node struct {
	ID              string
	UserID          string
	DeviceFP        string
	TrustScore      float64
	Status          string
	IsDatacenterASN bool
	LastHeartbeat   *time.Time
	CreatedAt       time.Time
}

type EnterpriseClient struct {
	ID              string
	CompanyName     string
	KYBStatus       string
	DeclaredUseCase string
	RateLimitGBDay  int
	RejectionReason string
	// APIKey is only ever populated in the registration response: the
	// database keeps a SHA-256 hash, so the key cannot be shown again.
	APIKey       string `json:",omitempty"`
	APIKeyPrefix string
	// CreditMinorUnits is the customer's prepaid balance, from the ledger.
	CreditMinorUnits int64
	CreatedAt        time.Time
}

type BandwidthSession struct {
	SessionID             string
	NodeID                string
	EnterpriseClientID    string
	SessionTokenHash      string
	rawToken              string
	Status                string
	GatewayConfirmedBytes uint64
	ClientReportedBytes   uint64
	MLFraudScore          *float64
	MLFraudFlag           bool
}

func (s *BandwidthSession) RawToken() string { return s.rawToken }

type LedgerEntry struct {
	ID               int64
	EntryGroupID     string
	AccountID        string
	AccountType      string
	Direction        string
	AmountMinorUnits int64
	Currency         string
	ReferenceType    string
	ReferenceID      string
	CreatedAt        time.Time
}

type Store struct {
	db *sql.DB
}

// maxDBConns bounds the connection pool. Code that holds a transaction must
// not also use s.db: each such call needs a second connection, and once
// every connection is held by a caller waiting for another, none is ever
// released.
const maxDBConns = 20

func NewStore() *Store {
	db, err := sql.Open("postgres", databaseURL())
	if err != nil {
		panic(fmt.Sprintf("failed to open database: %v", err))
	}
	// Retry briefly: in containerised deployments the database (or its DNS
	// name) can lag the application by a few seconds at startup.
	var pingErr error
	for attempt := 1; attempt <= 15; attempt++ {
		if pingErr = db.Ping(); pingErr == nil {
			break
		}
		log.Printf("database not reachable yet (attempt %d/15): %v", attempt, pingErr)
		time.Sleep(2 * time.Second)
	}
	if pingErr != nil {
		panic(fmt.Sprintf("failed to connect to database (is Postgres running and DATABASE_URL correct?): %v", pingErr))
	}
	db.SetMaxOpenConns(maxDBConns)
	db.SetMaxIdleConns(maxDBConns) // the default of 2 reconnects constantly under load
	return &Store{db: db}
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// RegisterNode creates the user row if it doesn't exist yet, then the node.
//
// publicKey is the device's Ed25519 key (base64), which later authenticates
// the node's tunnel. Registering the same device again with a new key
// replaces the key; registering without one keeps the key on file.
func (s *Store) RegisterNode(userID, deviceFP, publicKey string) (*Node, error) {
	if _, err := s.db.Exec(
		`INSERT INTO users (id, country_code, status) VALUES ($1, 'NGA', 'active')
		 ON CONFLICT (id) DO NOTHING`, userID); err != nil {
		return nil, fmt.Errorf("register node: %w", err)
	}

	n := &Node{UserID: userID, DeviceFP: deviceFP}
	row := s.db.QueryRow(
		`INSERT INTO nodes (user_id, device_fingerprint, os_type, public_key, trust_score, status)
		 VALUES ($1, $2, 'unspecified', COALESCE(NULLIF($3, ''), 'unspecified'), 50.0, 'pending_verification')
		 ON CONFLICT (user_id, device_fingerprint) DO UPDATE SET public_key = COALESCE(NULLIF($3, ''), nodes.public_key)
		 RETURNING id, trust_score, status, is_datacenter_asn, created_at`,
		userID, deviceFP, publicKey)
	if err := row.Scan(&n.ID, &n.TrustScore, &n.Status, &n.IsDatacenterASN, &n.CreatedAt); err != nil {
		return nil, fmt.Errorf("register node: %w", err)
	}
	return n, nil
}

func (s *Store) ApproveEnterpriseClient(id string) error {
	res, err := s.db.Exec(`UPDATE enterprise_clients SET kyb_status = 'approved' WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("enterprise client not found")
	}
	return nil
}

func (s *Store) RejectEnterpriseClient(id, reason string) error {
	res, err := s.db.Exec(`UPDATE enterprise_clients SET kyb_status = 'rejected', rejection_reason = $2 WHERE id = $1`, id, reason)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("enterprise client not found")
	}
	return nil
}

func (s *Store) ListNodes() []*Node {
	rows, err := s.db.Query(`SELECT id, user_id, device_fingerprint, trust_score, status, is_datacenter_asn, last_heartbeat_at, created_at FROM nodes ORDER BY created_at DESC`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []*Node
	for rows.Next() {
		n := &Node{}
		if err := rows.Scan(&n.ID, &n.UserID, &n.DeviceFP, &n.TrustScore, &n.Status, &n.IsDatacenterASN, &n.LastHeartbeat, &n.CreatedAt); err == nil {
			out = append(out, n)
		}
	}
	return out
}

func (s *Store) ListSessions() []*BandwidthSession {
	return s.querySessions(`SELECT session_id, node_id, enterprise_client_id, session_token_hash, status, gateway_confirmed_bytes, COALESCE(client_reported_bytes,0), ml_fraud_score, ml_fraud_flag FROM bandwidth_sessions ORDER BY started_at DESC LIMIT 200`)
}

// ListSessionsForEnterprise scopes results to one enterprise client — used
// by the enterprise portal, which should only ever see its own traffic,
// never the platform-wide view the admin console gets.
func (s *Store) ListSessionsForEnterprise(enterpriseID string) []*BandwidthSession {
	return s.querySessions(
		`SELECT session_id, node_id, enterprise_client_id, session_token_hash, status, gateway_confirmed_bytes, COALESCE(client_reported_bytes,0), ml_fraud_score, ml_fraud_flag
		 FROM bandwidth_sessions WHERE enterprise_client_id = $1 ORDER BY started_at DESC LIMIT 200`,
		enterpriseID)
}

func (s *Store) querySessions(query string, args ...any) []*BandwidthSession {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []*BandwidthSession
	for rows.Next() {
		sess := &BandwidthSession{}
		var score sql.NullFloat64
		if err := rows.Scan(&sess.SessionID, &sess.NodeID, &sess.EnterpriseClientID, &sess.SessionTokenHash, &sess.Status, &sess.GatewayConfirmedBytes, &sess.ClientReportedBytes, &score, &sess.MLFraudFlag); err == nil {
			if score.Valid {
				sess.MLFraudScore = &score.Float64
			}
			out = append(out, sess)
		}
	}
	return out
}

// CreateSession is still the hard KYB + eligibility gate — enforced here
// against real persisted node/enterprise state, not an in-memory map.
func (s *Store) CreateSession(nodeID, enterpriseID string) (*BandwidthSession, error) {
	var isDatacenter bool
	var nodeStatus string
	row := s.db.QueryRow(`SELECT is_datacenter_asn, status FROM nodes WHERE id = $1`, nodeID)
	if err := row.Scan(&isDatacenter, &nodeStatus); err != nil {
		return nil, fmt.Errorf("%w: unknown node", errNodeIneligible)
	}
	if err := nodeEligible(isDatacenter, nodeStatus); err != nil {
		return nil, err
	}

	var kybStatus string
	row = s.db.QueryRow(`SELECT kyb_status FROM enterprise_clients WHERE id = $1`, enterpriseID)
	if err := row.Scan(&kybStatus); err != nil {
		return nil, fmt.Errorf("unknown enterprise client")
	}
	if kybStatus != "approved" {
		return nil, fmt.Errorf("%w (kyb_status=%s) — no session issued", errEnterpriseNotApproved, kybStatus)
	}

	rawToken := randomHex(24)
	tokenHash := hashToken(rawToken)

	sess := &BandwidthSession{NodeID: nodeID, EnterpriseClientID: enterpriseID, Status: "open", rawToken: rawToken, SessionTokenHash: tokenHash}
	row = s.db.QueryRow(
		`INSERT INTO bandwidth_sessions (session_id, node_id, enterprise_client_id, session_token_hash, status)
		 VALUES (gen_random_uuid(), $1, $2, $3, 'open') RETURNING session_id`,
		nodeID, enterpriseID, tokenHash)
	if err := row.Scan(&sess.SessionID); err != nil {
		return nil, fmt.Errorf("failed to create session: %v", err)
	}
	return sess, nil
}

var (
	errUnknownSession          = errors.New("unknown session")
	errSessionAlreadyFinalized = errors.New("session already finalized")
)

// ClaimSession is what the gateway calls before relaying a single byte.
// It verifies the session token and atomically moves the session from
// 'open' to 'active', so each session token admits exactly one gateway
// connection: a second concurrent (or later) connection with the same
// token is refused instead of being metered and credited a second time.
func (s *Store) ClaimSession(sessionID, token string) bool {
	var storedHash string
	if err := s.db.QueryRow(`SELECT session_token_hash FROM bandwidth_sessions WHERE session_id = $1 AND status = 'open'`, sessionID).Scan(&storedHash); err != nil {
		return false
	}
	if subtle.ConstantTimeCompare([]byte(storedHash), []byte(hashToken(token))) != 1 {
		return false
	}
	res, err := s.db.Exec(`UPDATE bandwidth_sessions SET status = 'active', claimed_at = now() WHERE session_id = $1 AND status = 'open'`, sessionID)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n == 1
}

// FinalizeSession is still the ONLY place bytes become ledger credit, using
// only the gateway-confirmed figure. It is idempotent and race-free: the
// session row is locked for the whole transaction, only an 'open' or
// 'active' session can be finalized, and the earning is booked in the same
// transaction as the status change (plus a unique ledger reference), so a
// retried or concurrent finalize can never credit twice.
//
// Fraud scoring still runs (with its own 2s cap) and is still fail-open:
// a scoring outage leaves the session unscored, never uncredited.
//
// Scoring happens before the transaction opens, so no connection or row
// lock is held while waiting for the model (see maxDBConns). The status is
// checked again under the lock; the first check only avoids scoring a
// session that is already finalized.
func (s *Store) FinalizeSession(sessionID string, gatewayConfirmedBytes, clientReportedBytes uint64) (credited int64, err error) {
	var nodeID, status string
	err = s.db.QueryRow(`SELECT node_id, status FROM bandwidth_sessions WHERE session_id = $1`, sessionID).Scan(&nodeID, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, errUnknownSession
	}
	if err != nil {
		return 0, err
	}
	if status == "finalized" {
		return 0, errSessionAlreadyFinalized
	}
	score, flagged, scored := scoreSessionForFraud(sessionID, nodeID, gatewayConfirmedBytes, clientReportedBytes, s)

	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	err = tx.QueryRow(`SELECT status FROM bandwidth_sessions WHERE session_id = $1 FOR UPDATE`, sessionID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, errUnknownSession
	}
	if err != nil {
		return 0, err
	}
	if status == "finalized" {
		return 0, errSessionAlreadyFinalized
	}
	if status != "open" && status != "active" {
		return 0, fmt.Errorf("session cannot be finalized from status %q", status)
	}

	var userID string
	if err := tx.QueryRow(`SELECT user_id FROM nodes WHERE id = $1`, nodeID).Scan(&userID); err != nil {
		return 0, fmt.Errorf("session node lookup failed: %w", err)
	}

	amount := creditForBytes(gatewayConfirmedBytes, earningRateMinorPerGiB)

	var scoreArg, flagArg any
	if scored {
		scoreArg, flagArg = score, flagged
	}
	if _, err := tx.Exec(
		`UPDATE bandwidth_sessions
		    SET status = 'finalized', ended_at = now(),
		        gateway_confirmed_bytes = $2, client_reported_bytes = $3,
		        ml_fraud_score = COALESCE($4, ml_fraud_score), ml_fraud_flag = COALESCE($5, ml_fraud_flag),
		        credited_minor_units = $6
		  WHERE session_id = $1`,
		sessionID, gatewayConfirmedBytes, clientReportedBytes, scoreArg, flagArg, amount); err != nil {
		return 0, err
	}

	if flagged {
		// Graduated response: drop trust score, don't auto-ban on one flag.
		if _, err := tx.Exec(`UPDATE nodes SET trust_score = GREATEST(0, trust_score - 15) WHERE id = $1`, nodeID); err != nil {
			return 0, err
		}
	}

	if amount > 0 {
		if err := bookPair(tx, platformRevenueLeg, userLeg(userID), amount, "bandwidth_earning", sessionID); err != nil {
			return 0, err
		}
	}
	return amount, tx.Commit()
}

// AccountBalance returns a wallet's or customer's balance. If many entries
// have built up since the last checkpoint it first saves a new one, so the
// next read is short; failing to save one never fails the read.
func (s *Store) AccountBalance(accountID string) (int64, error) {
	st, err := readAccount(s.db, accountID)
	if err != nil {
		return 0, err
	}
	if st.tail >= checkpointAfterEntries && !isPlatformAccount(accountID) {
		if err := s.checkpointAccount(accountID); err != nil {
			log.Printf("checkpoint %s: %v", accountID, err)
		}
	}
	return st.balance, nil
}

func (s *Store) checkpointAccount(accountID string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockAccount(tx, accountID); err != nil {
		return err
	}
	if _, err := balanceTx(tx, accountID); err != nil {
		return err
	}
	return tx.Commit()
}

// ReserveForPayout (legacy internal endpoint) moves funds from a user's
// wallet into payout_clearing. The balance check and the debit happen in
// one transaction under a per-account lock, so concurrent reservations
// can't overdraw, and a reference can only be reserved once.
func (s *Store) ReserveForPayout(userID string, amount int64, referenceID string) error {
	if amount <= 0 {
		return errInvalidAmount
	}
	if referenceID == "" {
		return errors.New("reference id required")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockAccount(tx, userID); err != nil {
		return err
	}
	bal, err := balanceTx(tx, userID)
	if err != nil {
		return err
	}
	testHookAfterBalanceCheck()
	if bal < amount {
		return errInsufficientBalance
	}
	if err := bookPair(tx, userLeg(userID), payoutClearingLeg, amount, "payout", referenceID); err != nil {
		return err
	}
	return tx.Commit()
}

// ReverseForPayout (legacy internal endpoint) returns reserved funds to the
// user. It only succeeds if a matching reservation (same user, reference
// and amount) exists and has not already been reversed, so it can never
// create money.
func (s *Store) ReverseForPayout(userID string, amount int64, referenceID string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockAccount(tx, userID); err != nil {
		return err
	}
	var reserved int64
	err = tx.QueryRow(
		`SELECT amount_minor_units FROM ledger_entries
		  WHERE reference_type = 'payout' AND reference_id = $1 AND account_id = $2 AND direction = 'debit'`,
		referenceID, userID).Scan(&reserved)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("no reservation found for this user and reference")
	}
	if err != nil {
		return err
	}
	if reserved != amount {
		return fmt.Errorf("amount %d does not match the reserved amount %d", amount, reserved)
	}
	if err := bookPair(tx, payoutClearingLeg, userLeg(userID), amount, "payout_reversal", referenceID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) LedgerHistory(accountID string) []LedgerEntry {
	rows, err := s.db.Query(
		`SELECT id, entry_group_id, account_id, account_type, direction, amount_minor_units, currency, reference_type, reference_id, created_at
		 FROM ledger_entries WHERE account_id = $1 ORDER BY created_at DESC LIMIT 200`, accountID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []LedgerEntry
	for rows.Next() {
		var e LedgerEntry
		if err := rows.Scan(&e.ID, &e.EntryGroupID, &e.AccountID, &e.AccountType, &e.Direction, &e.AmountMinorUnits, &e.Currency, &e.ReferenceType, &e.ReferenceID, &e.CreatedAt); err == nil {
			out = append(out, e)
		}
	}
	return out
}

func hashToken(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}
