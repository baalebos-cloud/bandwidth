package main

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"sort"
	"strconv"

	"github.com/lib/pq"
)

// Fixed platform account names. account_id is TEXT on purpose (see
// db/schema.sql): it holds either a user id or one of these names.
const (
	accountPlatformRevenue = "platform_revenue"
	accountPayoutClearing  = "payout_clearing"
	// accountPayoutSettled represents money that has left the platform
	// through a payout provider. A successful payout moves the reserved
	// amount out of payout_clearing into this account, so payout_clearing
	// only ever holds funds for payouts that are still in flight.
	accountPayoutSettled = "payout_settled"
	// accountPlatformCash is the other side of customer top-ups. Its debit
	// balance is the total customers have paid in by bank transfer.
	accountPlatformCash = "platform_cash"
)

// isPlatformAccount separates the shared platform accounts, which nearly
// every booking touches and which are therefore never locked, from the
// wallets and customer accounts, which always are.
func isPlatformAccount(accountID string) bool {
	switch accountID {
	case accountPlatformRevenue, accountPayoutClearing, accountPayoutSettled, accountPlatformCash:
		return true
	}
	return false
}

var (
	errInsufficientBalance = errors.New("insufficient balance")
	errDuplicateBooking    = errors.New("ledger reference already booked")
	errInvalidAmount       = errors.New("amount must be a positive integer number of minor units")
)

// bytesPerGiB is the billing unit for bandwidth earnings.
const bytesPerGiB = 1 << 30

// earningRateMinorPerGiB is what a node owner earns per GiB the gateway
// confirmed, in minor units (kobo). Default 40000 = NGN 400/GiB, the same
// effective rate as the original float formula (40 * 1000 per GB).
var earningRateMinorPerGiB = mustParseRate("EARNING_RATE_MINOR_PER_GIB", "40000")

func mustParseRate(name, def string) uint64 {
	s := envOr(name, def)
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil || v == 0 || v > math.MaxInt64 {
		panic(fmt.Sprintf("%s must be a positive integer, got %q", name, s))
	}
	return v
}

// creditForBytes converts gateway-confirmed bytes into minor units using
// integer arithmetic only (rounding down), with a 128-bit intermediate so
// large byte counts cannot overflow. Returns 0 for a session too small to
// earn a whole minor unit: such sessions are finalized but book nothing,
// so empty or near-empty sessions can't be farmed for a minimum credit.
func creditForBytes(gatewayBytes, ratePerGiB uint64) int64 {
	hi, lo := bits.Mul64(gatewayBytes, ratePerGiB)
	if hi >= bytesPerGiB { // quotient would not fit in 64 bits
		return int64(^uint64(0) >> 1)
	}
	q, _ := bits.Div64(hi, lo, bytesPerGiB)
	if q > uint64(^uint64(0)>>1) {
		return int64(^uint64(0) >> 1)
	}
	return int64(q)
}

// lockAccount serialises every balance-changing operation on one account
// for the rest of the transaction, so check-then-debit can't race.
func lockAccount(tx *sql.Tx, accountID string) error {
	_, err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "ledger:"+accountID)
	return err
}

// lockAccounts locks every wallet and customer account given, always in the
// same order so two bookings can't deadlock. Platform accounts are skipped.
func lockAccounts(tx *sql.Tx, accounts ...string) error {
	accounts = append([]string(nil), accounts...)
	sort.Strings(accounts)
	for _, a := range accounts {
		if isPlatformAccount(a) {
			continue
		}
		if err := lockAccount(tx, a); err != nil {
			return err
		}
	}
	return nil
}

// checkpointAfterEntries is how many entries an account may collect after
// its last checkpoint before the next balance read saves a new one.
var checkpointAfterEntries int64 = 500

// accountState is a balance together with what a checkpoint of it needs.
type accountState struct {
	balance   int64
	lastEntry int64 // newest entry included in balance
	tail      int64 // entries added up on top of the checkpoint
}

type rowQuerier interface {
	QueryRow(query string, args ...any) *sql.Row
}

// readAccount adds the entries after the account's checkpoint to the saved
// balance. Two statements are safe: a checkpoint stays correct after a newer
// one replaces it, because the entries it covers never change. They are also
// faster than one, because Postgres plans the second knowing the entry id.
func readAccount(q rowQuerier, accountID string) (st accountState, err error) {
	var through, saved int64
	err = q.QueryRow(`SELECT through_entry_id, balance_minor_units FROM account_checkpoints WHERE account_id = $1`,
		accountID).Scan(&through, &saved)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return st, err
	}
	err = q.QueryRow(
		`SELECT COALESCE(SUM(CASE WHEN direction='credit' THEN amount_minor_units ELSE -amount_minor_units END), 0),
		        COALESCE(MAX(id), 0), COUNT(*)
		   FROM ledger_entries WHERE account_id = $1 AND id > $2`,
		accountID, through).Scan(&st.balance, &st.lastEntry, &st.tail)
	st.balance += saved
	return st, err
}

// balanceTx reads a balance inside a transaction that already holds the
// account's lock, and saves a checkpoint when enough entries have built up.
//
// Entry ids are handed out before commit, so a checkpoint is only correct if
// no other transaction can still commit an older entry for the account. The
// lock guarantees that, because bookGroup takes it for every booking.
func balanceTx(tx *sql.Tx, accountID string) (int64, error) {
	st, err := readAccount(tx, accountID)
	if err != nil {
		return 0, err
	}
	if st.tail >= checkpointAfterEntries && st.tail > 0 && !isPlatformAccount(accountID) {
		_, err = tx.Exec(
			`INSERT INTO account_checkpoints (account_id, through_entry_id, balance_minor_units)
			 VALUES ($1, $2, $3)
			 ON CONFLICT (account_id) DO UPDATE
			    SET through_entry_id = EXCLUDED.through_entry_id,
			        balance_minor_units = EXCLUDED.balance_minor_units, created_at = now()`,
			accountID, st.lastEntry, st.balance)
	}
	return st.balance, err
}

// testHookAfterBalanceCheck runs between reading a balance and booking
// against it. Tests use it to widen that window so a missing lock shows up
// as a real overdraft instead of depending on scheduler luck.
var testHookAfterBalanceCheck = func() {}

type ledgerLeg struct {
	account, accountType string
}

type entry struct {
	leg       ledgerLeg
	direction string
	amount    int64
}

// bookPair moves an amount from one account to another; see bookGroup.
func bookPair(tx *sql.Tx, debit, credit ledgerLeg, amount int64, referenceType, referenceID string) error {
	if amount <= 0 {
		return errInvalidAmount
	}
	return bookGroup(tx, referenceType, referenceID, entry{debit, "debit", amount}, entry{credit, "credit", amount})
}

// bookGroup writes one balanced entry group, all tagged with the same
// reference. Entries of zero are left out. The unique index on
// (reference_type, reference_id, account_id, direction) turns a replay into
// errDuplicateBooking instead of a second booking.
//
// It locks every wallet or customer account involved itself, so no booking
// can slip past a checkpoint (see balanceTx). The lock is re-entrant:
// callers that check a balance first already hold it.
func bookGroup(tx *sql.Tx, referenceType, referenceID string, entries ...entry) error {
	var sum int64
	var accounts []string
	for _, e := range entries {
		if e.amount < 0 {
			return errInvalidAmount
		}
		if e.direction == "credit" {
			sum += e.amount
		} else {
			sum -= e.amount
		}
		accounts = append(accounts, e.leg.account)
	}
	if sum != 0 {
		return fmt.Errorf("unbalanced booking %s %s", referenceType, referenceID)
	}
	if err := lockAccounts(tx, accounts...); err != nil {
		return err
	}
	groupID := randomHex(16)
	for _, e := range entries {
		if e.amount == 0 {
			continue
		}
		if _, err := tx.Exec(
			`INSERT INTO ledger_entries (entry_group_id, account_id, account_type, direction, amount_minor_units, currency, reference_type, reference_id)
			 VALUES ($1, $2, $3, $4, $5, 'NGN', $6, $7)`,
			groupID, e.leg.account, e.leg.accountType, e.direction, e.amount, referenceType, referenceID); err != nil {
			return mapLedgerErr(err)
		}
	}
	return nil
}

func mapLedgerErr(err error) error {
	var pqErr *pq.Error
	if errors.As(err, &pqErr) && pqErr.Code == "23505" { // unique_violation
		return errDuplicateBooking
	}
	return err
}

// customerAccount is the ledger account holding a customer's prepaid credit.
func customerAccount(enterpriseID string) string { return "ent:" + enterpriseID }

func customerLeg(enterpriseID string) ledgerLeg {
	return ledgerLeg{customerAccount(enterpriseID), "customer_credit"}
}

func userLeg(userID string) ledgerLeg { return ledgerLeg{userID, "user_wallet"} }

var (
	platformRevenueLeg = ledgerLeg{accountPlatformRevenue, "platform_revenue"}
	payoutClearingLeg  = ledgerLeg{accountPayoutClearing, "payout_clearing"}
	payoutSettledLeg   = ledgerLeg{accountPayoutSettled, "payout_settled"}
	platformCashLeg    = ledgerLeg{accountPlatformCash, "platform_cash"}
)
