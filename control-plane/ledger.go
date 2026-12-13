package main

import (
	"database/sql"
	"errors"
	"fmt"
	"math/bits"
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
)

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
var earningRateMinorPerGiB = mustParseRate(envOr("EARNING_RATE_MINOR_PER_GIB", "40000"))

func mustParseRate(s string) uint64 {
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil || v == 0 {
		panic(fmt.Sprintf("EARNING_RATE_MINOR_PER_GIB must be a positive integer, got %q", s))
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

func balanceTx(tx *sql.Tx, accountID string) (int64, error) {
	var bal sql.NullInt64
	err := tx.QueryRow(
		`SELECT SUM(CASE WHEN direction='credit' THEN amount_minor_units ELSE -amount_minor_units END)
		 FROM ledger_entries WHERE account_id = $1`, accountID).Scan(&bal)
	return bal.Int64, err
}

// testHookAfterBalanceCheck runs between reading a balance and booking
// against it. Tests use it to widen that window so a missing lock shows up
// as a real overdraft instead of depending on scheduler luck.
var testHookAfterBalanceCheck = func() {}

type ledgerLeg struct {
	account, accountType string
}

// bookPair writes one balanced entry group: amount debited from `debit`
// and credited to `credit`, both tagged with the same reference. The
// unique index on (reference_type, reference_id, account_id, direction)
// turns a replay into errDuplicateBooking instead of a second booking.
func bookPair(tx *sql.Tx, debit, credit ledgerLeg, amount int64, referenceType, referenceID string) error {
	if amount <= 0 {
		return errInvalidAmount
	}
	groupID := randomHex(16)
	const q = `INSERT INTO ledger_entries (entry_group_id, account_id, account_type, direction, amount_minor_units, currency, reference_type, reference_id)
	           VALUES ($1, $2, $3, $4, $5, 'NGN', $6, $7)`
	if _, err := tx.Exec(q, groupID, debit.account, debit.accountType, "debit", amount, referenceType, referenceID); err != nil {
		return mapLedgerErr(err)
	}
	if _, err := tx.Exec(q, groupID, credit.account, credit.accountType, "credit", amount, referenceType, referenceID); err != nil {
		return mapLedgerErr(err)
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

func userLeg(userID string) ledgerLeg { return ledgerLeg{userID, "user_wallet"} }

var (
	platformRevenueLeg = ledgerLeg{accountPlatformRevenue, "platform_revenue"}
	payoutClearingLeg  = ledgerLeg{accountPayoutClearing, "payout_clearing"}
	payoutSettledLeg   = ledgerLeg{accountPayoutSettled, "payout_settled"}
)
