package main

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lib/pq"
)

// ---------------------------------------------------------------------
// Prepaid customer credit (Phase 3b-1). An admin records each bank
// transfer; the top-up row and its ledger booking commit together.
// ---------------------------------------------------------------------

const (
	// maxTopUpMinorUnits (NGN 100 million) only exists to catch typing
	// mistakes: the ledger is append-only, so an extra zero can't be edited
	// away afterwards.
	maxTopUpMinorUnits  = 100_000_000_00
	minBankReferenceLen = 4
	maxBankReferenceLen = 100
	maxTopUpNoteLen     = 500
	topUpListLimit      = 200
)

var (
	errDuplicateTopUp    = errors.New("this bank reference has already been credited")
	errEnterpriseUnknown = errors.New("enterprise client not found")
)

type TopUp struct {
	ID                 string
	EnterpriseClientID string
	CompanyName        string
	AmountMinorUnits   int64
	BankReference      string
	// Note is internal and is left out of what the customer sees.
	Note      string `json:",omitempty"`
	CreatedAt time.Time
}

// normalizeBankReference removes spaces and case, so one transfer can't be
// credited twice by typing its reference differently. Only visible ASCII is
// accepted: look-alike or invisible characters would defeat that.
func normalizeBankReference(ref string) (string, error) {
	ref = strings.ToUpper(strings.Join(strings.Fields(ref), ""))
	for _, c := range ref {
		if c < '!' || c > '~' {
			return "", fmt.Errorf("%w: BankReference may only contain letters, digits and punctuation", errValidation)
		}
	}
	if len(ref) < minBankReferenceLen || len(ref) > maxBankReferenceLen {
		return "", fmt.Errorf("%w: BankReference must be %d to %d characters", errValidation, minBankReferenceLen, maxBankReferenceLen)
	}
	return ref, nil
}

const topUpColumns = `t.id, t.enterprise_client_id, c.company_name, t.amount_minor_units, t.bank_reference, t.note, t.created_at`

func scanTopUp(r rowScanner) (*TopUp, error) {
	t := &TopUp{}
	err := r.Scan(&t.ID, &t.EnterpriseClientID, &t.CompanyName, &t.AmountMinorUnits, &t.BankReference, &t.Note, &t.CreatedAt)
	return t, err
}

// TopUpCustomer credits a bank transfer to an approved customer. A bank
// reference is credited once, ever: a repeat returns the original top-up
// with errDuplicateTopUp and moves no money.
func (s *Store) TopUpCustomer(enterpriseID string, amount int64, bankReference, note string) (*TopUp, error) {
	if amount <= 0 || amount > maxTopUpMinorUnits {
		return nil, fmt.Errorf("%w: AmountMinorUnits must be between 1 and %d", errValidation, int64(maxTopUpMinorUnits))
	}
	ref, err := normalizeBankReference(bankReference)
	if err != nil {
		return nil, err
	}
	note = strings.TrimSpace(note)
	if utf8.RuneCountInString(note) > maxTopUpNoteLen || strings.ContainsRune(note, 0) {
		return nil, fmt.Errorf("%w: Note must be plain text of at most %d characters", errValidation, maxTopUpNoteLen)
	}

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	// FOR SHARE: the customer can't be rejected between this check and the
	// booking.
	var kybStatus string
	err = tx.QueryRow(`SELECT kyb_status FROM enterprise_clients WHERE id = $1 FOR SHARE`, enterpriseID).Scan(&kybStatus)
	if errors.Is(err, sql.ErrNoRows) || isPQCode(err, "22P02") { // 22P02: not a UUID
		return nil, errEnterpriseUnknown
	}
	if err != nil {
		return nil, err
	}
	if kybStatus != "approved" {
		return nil, fmt.Errorf("%w (kyb_status=%s); no credit booked", errEnterpriseNotApproved, kybStatus)
	}

	t, err := scanTopUp(tx.QueryRow(
		`WITH t AS (
		   INSERT INTO enterprise_topups (enterprise_client_id, amount_minor_units, bank_reference, note)
		   VALUES ($1, $2, $3, $4) RETURNING *)
		 SELECT `+topUpColumns+` FROM t JOIN enterprise_clients c ON c.id = t.enterprise_client_id`,
		enterpriseID, amount, ref, note))
	if isPQCode(err, "23505") { // unique_violation
		tx.Rollback() // release this connection before using another
		existing, lookupErr := scanTopUp(s.db.QueryRow(
			`SELECT `+topUpColumns+` FROM enterprise_topups t JOIN enterprise_clients c ON c.id = t.enterprise_client_id
			  WHERE t.bank_reference = $1`, ref))
		if lookupErr != nil {
			return nil, lookupErr
		}
		return existing, errDuplicateTopUp
	}
	if err != nil {
		return nil, err
	}
	if err := bookPair(tx, platformCashLeg, customerLeg(t.EnterpriseClientID), amount, "customer_topup", t.ID); err != nil {
		return nil, err
	}
	return t, tx.Commit()
}

func isPQCode(err error, code pq.ErrorCode) bool {
	var pqErr *pq.Error
	return errors.As(err, &pqErr) && pqErr.Code == code
}

// ListTopUps returns the newest top-ups, for one customer or (with an empty
// id) for all of them.
func (s *Store) ListTopUps(enterpriseID string) ([]*TopUp, error) {
	query := `SELECT ` + topUpColumns + ` FROM enterprise_topups t JOIN enterprise_clients c ON c.id = t.enterprise_client_id`
	args := []any{topUpListLimit}
	if enterpriseID != "" {
		query += ` WHERE t.enterprise_client_id = $2`
		args = append(args, enterpriseID)
	}
	rows, err := s.db.Query(query+` ORDER BY t.created_at DESC LIMIT $1`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*TopUp{}
	for rows.Next() {
		t, err := scanTopUp(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func handleTopUp(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AmountMinorUnits    int64
		BankReference, Note string
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	t, err := store.TopUpCustomer(r.PathValue("id"), req.AmountMinorUnits, req.BankReference, req.Note)
	switch {
	case errors.Is(err, errValidation):
		writeJSON(w, 400, map[string]string{"error": err.Error()})
	case errors.Is(err, errEnterpriseUnknown):
		writeJSON(w, 404, map[string]string{"error": err.Error()})
	case errors.Is(err, errEnterpriseNotApproved):
		writeJSON(w, 403, map[string]string{"error": err.Error()})
	case errors.Is(err, errDuplicateTopUp):
		// Shows the original, so an admin whose first request timed out can
		// see that it went through.
		writeJSON(w, 409, map[string]any{"error": err.Error(), "existing": t})
	case err != nil:
		log.Printf("top-up failed: %v", err)
		writeJSON(w, 500, map[string]string{"error": "top-up failed; check the top-up list before retrying"})
	default:
		writeJSON(w, 201, t)
	}
}

func handleListTopUps(w http.ResponseWriter, r *http.Request) {
	list, err := store.ListTopUps("")
	if err != nil {
		log.Printf("list top-ups failed: %v", err)
		writeJSON(w, 500, map[string]string{"error": "could not list top-ups"})
		return
	}
	writeJSON(w, 200, list)
}

func handleListMyTopUps(w http.ResponseWriter, r *http.Request, enterpriseID string) {
	list, err := store.ListTopUps(enterpriseID)
	if err != nil {
		log.Printf("list top-ups failed: %v", err)
		writeJSON(w, 500, map[string]string{"error": "could not list top-ups"})
		return
	}
	for _, t := range list {
		t.Note = ""
	}
	writeJSON(w, 200, list)
}
