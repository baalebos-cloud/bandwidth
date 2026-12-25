package main

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// Payout requests are persisted here (they used to live only in the
// payout engine's memory), and every state change that moves money is
// done in the same database transaction as the ledger booking:
//
//	reserved ──► submitted ──► success       (clearing → payout_settled)
//	                 │    └──► failed        (clearing → user, reversal)
//	                 └──────► needs_review   (funds stay in clearing; ops
//	                                          or a later requery resolves it
//	                                          to success or failed)
//
// The payout engine orchestrates providers but can only move a payout
// along these edges, each guarded by the expected current status, so a
// retried or concurrent call can't settle or reverse a payout twice.

type Payout struct {
	ID                string     `json:"id"`
	UserID            string     `json:"userId"`
	IdempotencyKey    string     `json:"idempotencyKey"`
	Amount            int64      `json:"amount"`
	Rail              string     `json:"rail"`
	Phone             string     `json:"phone,omitempty"`
	Network           string     `json:"network,omitempty"`
	Status            string     `json:"status"`
	Provider          string     `json:"provider,omitempty"`
	ProviderReference string     `json:"providerReference,omitempty"`
	ProviderRequestID string     `json:"providerRequestId,omitempty"`
	FailureReason     string     `json:"failureReason,omitempty"`
	CreatedAt         time.Time  `json:"createdAt"`
	UpdatedAt         *time.Time `json:"updatedAt,omitempty"`
}

const payoutColumns = `id, user_id, idempotency_key, amount_minor_units, rail, COALESCE(phone,''), COALESCE(network,''), status,
	COALESCE(provider,''), COALESCE(provider_reference,''), COALESCE(provider_request_id,''), COALESCE(failure_reason,''), created_at, updated_at`

type rowScanner interface{ Scan(...any) error }

func scanPayout(r rowScanner) (*Payout, error) {
	p := &Payout{}
	var updated time.Time
	err := r.Scan(&p.ID, &p.UserID, &p.IdempotencyKey, &p.Amount, &p.Rail, &p.Phone, &p.Network, &p.Status,
		&p.Provider, &p.ProviderReference, &p.ProviderRequestID, &p.FailureReason, &p.CreatedAt, &updated)
	if err != nil {
		return nil, err
	}
	p.UpdatedAt = &updated
	return p, nil
}

var (
	errPayoutNotFound   = errors.New("payout not found")
	errPayoutTransition = errors.New("payout is not in the expected state")
	errIdempotencyReuse = errors.New("idempotency key already used for a different payout request")
)

// validTransitions lists the only status edges a payout may take.
var validTransitions = map[string][]string{
	"reserved":     {"submitted", "failed"},
	"submitted":    {"submitted", "success", "failed", "needs_review"},
	"needs_review": {"success", "failed"},
}

func transitionAllowed(from, to string) bool {
	for _, t := range validTransitions[from] {
		if t == to {
			return true
		}
	}
	return false
}

type CreatePayoutInput struct {
	UserID, IdempotencyKey, Rail, Phone, Network string
	Amount                                       int64
}

// CreatePayout reserves the funds and records the payout in one
// transaction, under the user's ledger lock. Replaying the same
// idempotency key returns the original payout (created=false) without
// reserving again; reusing the key with different parameters is refused.
func (s *Store) CreatePayout(in CreatePayoutInput) (p *Payout, created bool, err error) {
	if in.Amount <= 0 {
		return nil, false, errInvalidAmount
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	if err := lockAccount(tx, in.UserID); err != nil {
		return nil, false, err
	}

	existing, err := scanPayout(tx.QueryRow(`SELECT `+payoutColumns+` FROM payout_requests WHERE user_id = $1 AND idempotency_key = $2`, in.UserID, in.IdempotencyKey))
	if err == nil {
		if existing.Amount != in.Amount || existing.Rail != in.Rail || existing.Phone != in.Phone || existing.Network != in.Network {
			return nil, false, errIdempotencyReuse
		}
		return existing, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, false, err
	}

	bal, err := balanceTx(tx, in.UserID)
	if err != nil {
		return nil, false, err
	}
	testHookAfterBalanceCheck()
	if bal < in.Amount {
		return nil, false, errInsufficientBalance
	}

	p, err = scanPayout(tx.QueryRow(
		`INSERT INTO payout_requests (user_id, idempotency_key, amount_minor_units, rail, phone, network, status)
		 VALUES ($1, $2, $3, $4, NULLIF($5,''), NULLIF($6,''), 'reserved')
		 RETURNING `+payoutColumns,
		in.UserID, in.IdempotencyKey, in.Amount, in.Rail, in.Phone, in.Network))
	if err != nil {
		return nil, false, err
	}
	if err := bookPair(tx, userLeg(in.UserID), payoutClearingLeg, in.Amount, "payout", p.ID); err != nil {
		return nil, false, err
	}
	return p, true, tx.Commit()
}

type TransitionInput struct {
	ID, From, To                                         string
	Provider, ProviderReference, ProviderRequestID, Note string
}

// TransitionPayout moves a payout along one allowed edge, guarded by its
// current status, and books the matching ledger entries in the same
// transaction: success settles clearing → payout_settled; failed returns
// the funds to the user. Provider fields are only overwritten when given.
func (s *Store) TransitionPayout(in TransitionInput) (*Payout, error) {
	if !transitionAllowed(in.From, in.To) {
		return nil, fmt.Errorf("transition %s -> %s is not allowed", in.From, in.To)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	cur, err := scanPayout(tx.QueryRow(`SELECT `+payoutColumns+` FROM payout_requests WHERE id = $1 FOR UPDATE`, in.ID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errPayoutNotFound
	}
	if err != nil {
		return nil, err
	}
	if cur.Status != in.From {
		return cur, errPayoutTransition
	}

	failure := ""
	if in.To == "failed" || in.To == "needs_review" {
		failure = in.Note
	}
	p, err := scanPayout(tx.QueryRow(
		`UPDATE payout_requests
		    SET status = $2,
		        provider = COALESCE(NULLIF($3,''), provider),
		        provider_reference = COALESCE(NULLIF($4,''), provider_reference),
		        provider_request_id = COALESCE(NULLIF($5,''), provider_request_id),
		        failure_reason = CASE WHEN $6 = '' THEN failure_reason ELSE $6 END,
		        updated_at = now()
		  WHERE id = $1
		  RETURNING `+payoutColumns,
		in.ID, in.To, in.Provider, in.ProviderReference, in.ProviderRequestID, failure))
	if err != nil {
		return nil, err
	}

	if in.From != in.To {
		switch in.To {
		case "success":
			if err := bookPair(tx, payoutClearingLeg, payoutSettledLeg, p.Amount, "payout_settlement", p.ID); err != nil {
				return nil, err
			}
		case "failed":
			if err := lockAccount(tx, p.UserID); err != nil {
				return nil, err
			}
			if err := bookPair(tx, payoutClearingLeg, userLeg(p.UserID), p.Amount, "payout_reversal", p.ID); err != nil {
				return nil, err
			}
		}
	}
	return p, tx.Commit()
}

func (s *Store) GetPayout(id string) (*Payout, error) {
	p, err := scanPayout(s.db.QueryRow(`SELECT `+payoutColumns+` FROM payout_requests WHERE id = $1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errPayoutNotFound
	}
	return p, err
}

// ListPayouts returns payouts, optionally filtered by user and/or a set of
// statuses, newest first.
func (s *Store) ListPayouts(userID string, statuses []string, limit int) ([]*Payout, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	q := `SELECT ` + payoutColumns + ` FROM payout_requests WHERE ($1 = '' OR user_id = $1)`
	args := []any{userID}
	if len(statuses) > 0 {
		q += ` AND status = ANY($2) ORDER BY created_at DESC LIMIT $3`
		args = append(args, pqStringArray(statuses), limit)
	} else {
		q += ` ORDER BY created_at DESC LIMIT $2`
		args = append(args, limit)
	}
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Payout{}
	for rows.Next() {
		p, err := scanPayout(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ListPayoutsAfter pages through payouts oldest first: pass the last id of
// one page to get the next, or "" for the first. Unlike ListPayouts it can
// reach every row, which the payout engine's recovery sweep depends on.
func (s *Store) ListPayoutsAfter(userID string, statuses []string, afterID string, limit int) ([]*Payout, error) {
	rows, err := s.db.Query(`SELECT `+payoutColumns+` FROM payout_requests
		 WHERE ($1 = '' OR user_id = $1)
		   AND (cardinality($2::text[]) = 0 OR status = ANY($2))
		   AND ($3 = '' OR (created_at, id) > (SELECT created_at, id FROM payout_requests WHERE id = NULLIF($3, '')::uuid))
		 ORDER BY created_at, id LIMIT $4`, userID, pqStringArray(append([]string{}, statuses...)), afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Payout{}
	for rows.Next() {
		p, err := scanPayout(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------
// Internal HTTP handlers (Bearer: INTERNAL_SERVICE_KEY, payout engine)
// ---------------------------------------------------------------------

func handleInternalCreatePayout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
		return
	}
	var in CreatePayoutInput
	if err := decodeJSON(r, &in); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid JSON body"})
		return
	}
	if in.UserID == "" || in.IdempotencyKey == "" || in.Rail == "" {
		writeJSON(w, 400, map[string]string{"error": "UserID, IdempotencyKey and Rail are required"})
		return
	}
	p, created, err := store.CreatePayout(in)
	switch {
	case errors.Is(err, errInsufficientBalance):
		writeJSON(w, 402, map[string]string{"error": err.Error()})
	case errors.Is(err, errIdempotencyReuse):
		writeJSON(w, 409, map[string]string{"error": err.Error()})
	case errors.Is(err, errInvalidAmount):
		writeJSON(w, 400, map[string]string{"error": err.Error()})
	case err != nil:
		writeJSON(w, 500, map[string]string{"error": "could not create payout"})
	case created:
		writeJSON(w, 201, p)
	default:
		writeJSON(w, 200, p) // idempotent replay: the original payout
	}
}

func handleInternalTransitionPayout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
		return
	}
	var in TransitionInput
	if err := decodeJSON(r, &in); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid JSON body"})
		return
	}
	p, err := store.TransitionPayout(in)
	switch {
	case errors.Is(err, errPayoutNotFound):
		writeJSON(w, 404, map[string]string{"error": err.Error()})
	case errors.Is(err, errPayoutTransition):
		writeJSON(w, 409, map[string]any{"error": err.Error(), "payout": p})
	case err != nil:
		writeJSON(w, 400, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, 200, p)
	}
}

// handleInternalListPayouts: GET ?user_id=&status=a,b&id=
// With order=oldest&after=<id> it pages through every match, oldest first.
func handleInternalListPayouts(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if id := q.Get("id"); id != "" {
		p, err := store.GetPayout(id)
		if err != nil {
			writeJSON(w, 404, map[string]string{"error": "payout not found"})
			return
		}
		writeJSON(w, 200, p)
		return
	}
	var statuses []string
	if st := q.Get("status"); st != "" {
		statuses = splitCSV(st)
	}
	var list []*Payout
	var err error
	if q.Get("order") == "oldest" {
		list, err = store.ListPayoutsAfter(q.Get("user_id"), statuses, q.Get("after"), 200)
	} else {
		list, err = store.ListPayouts(q.Get("user_id"), statuses, 200)
	}
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "could not list payouts"})
		return
	}
	writeJSON(w, 200, list)
}
