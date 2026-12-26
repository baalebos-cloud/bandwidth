package main

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math"
	"math/bits"
	"net/http"
	"sort"
	"time"

	"github.com/lib/pq"
)

// ---------------------------------------------------------------------
// Prepaid metering (Phase 3b-2).
//
// The gateway reserves credit for a customer (a lease), relays against it,
// and reports each session's total bytes so far. Reports become rows in
// usage_hourly. BookUsage turns each finished row into one ledger group,
// and is the only place bytes become money.
// ---------------------------------------------------------------------

var (
	// customerPriceMinorPerGiB is what a customer pays per GiB, in kobo.
	customerPriceMinorPerGiB = mustParseRate("CUSTOMER_PRICE_MINOR_PER_GIB", "100000")

	leaseMaxBytes int64 = bytesPerGiB
	leaseTTL            = 5 * time.Minute

	// usageBookingPeriod is how much usage one booking covers. Shorter
	// periods mean more ledger rows; the test stack uses a few seconds.
	usageBookingPeriod = envSeconds("USAGE_BOOKING_PERIOD", time.Hour)
)

func envSeconds(name string, def time.Duration) time.Duration {
	v := envOr(name, "")
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < time.Second || d > time.Hour || time.Hour%d != 0 {
		panic(fmt.Sprintf("%s must divide an hour evenly, from 1s to 1h, got %q", name, v))
	}
	return d
}

// checkPrices keeps relaying through your own node a loss: what comes back
// as earnings must always be less than what was paid.
func checkPrices(customer, node uint64) error {
	if customer <= node {
		return fmt.Errorf("CUSTOMER_PRICE_MINOR_PER_GIB (%d) must be above EARNING_RATE_MINOR_PER_GIB (%d), or a customer could profit from its own node", customer, node)
	}
	return nil
}

// bytesForCredit is how many whole bytes an amount pays for, at most limit.
func bytesForCredit(amount int64, pricePerGiB uint64, limit int64) int64 {
	if amount <= 0 || limit <= 0 {
		return 0
	}
	hi, lo := bits.Mul64(uint64(amount), bytesPerGiB)
	if hi >= pricePerGiB {
		return limit
	}
	q, _ := bits.Div64(hi, lo, pricePerGiB)
	if q > uint64(limit) {
		return limit
	}
	return int64(q)
}

// SessionTotal is a gateway's own count of everything relayed for a session
// so far. Totals, not increments: a repeated or late report changes nothing
// and a lost one is covered by the next.
type SessionTotal struct {
	SessionID string
	Bytes     uint64
	Final     bool // the session has ended
}

type usageKey struct{ enterpriseID, nodeID string }

// RecordUsage stores a batch of session totals. The increase of each total
// is added to the current period's usage and taken off the gateway's lease.
// Unknown sessions are ignored. An ended session still accepts a higher
// total, so bytes reported late, after an outage, are not lost.
func (s *Store) RecordUsage(gatewayID string, totals []SessionTotal) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := recordUsage(tx, gatewayID, totals); err != nil {
		return err
	}
	return tx.Commit()
}

func recordUsage(tx *sql.Tx, gatewayID string, totals []SessionTotal) error {
	reported := make(map[string]SessionTotal, len(totals))
	ids := make([]string, 0, len(totals))
	for _, t := range totals {
		if t.Bytes > math.MaxInt64 {
			return fmt.Errorf("%w: byte total out of range", errValidation)
		}
		old, seen := reported[t.SessionID]
		if !seen {
			ids = append(ids, t.SessionID)
		}
		t.Bytes, t.Final = max(t.Bytes, old.Bytes), t.Final || old.Final
		reported[t.SessionID] = t
	}

	// Rows are always locked in id order, so two batches can't deadlock.
	rows, err := tx.Query(
		`SELECT session_id, enterprise_client_id, node_id, gateway_confirmed_bytes, status
		   FROM bandwidth_sessions WHERE session_id = ANY($1::uuid[]) ORDER BY session_id FOR UPDATE`, pq.Array(ids))
	if isPQCode(err, "22P02") { // not a UUID
		return fmt.Errorf("%w: malformed session id", errValidation)
	}
	if err != nil {
		return err
	}
	var upIDs []string
	var upBytes []int64
	var upFinal []bool
	usage := map[usageKey]int64{}
	perCustomer := map[string]int64{}
	for rows.Next() {
		var id, status string
		var k usageKey
		var have int64
		if err := rows.Scan(&id, &k.enterpriseID, &k.nodeID, &have, &status); err != nil {
			rows.Close()
			return err
		}
		r := reported[id]
		delta := int64(r.Bytes) - have
		if status == "finalized" && delta <= 0 {
			continue
		}
		upIDs = append(upIDs, id)
		upBytes = append(upBytes, max(int64(r.Bytes), have))
		upFinal = append(upFinal, r.Final)
		if delta > 0 {
			usage[k] += delta
			perCustomer[k.enterpriseID] += delta
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(upIDs) == 0 {
		return nil
	}
	if _, err := tx.Exec(
		`UPDATE bandwidth_sessions s
		    SET gateway_confirmed_bytes = r.bytes, last_report_at = now(),
		        status = CASE WHEN r.final THEN 'finalized' ELSE s.status END,
		        ended_at = CASE WHEN r.final THEN COALESCE(s.ended_at, now()) ELSE s.ended_at END
		   FROM unnest($1::uuid[], $2::bigint[], $3::bool[]) AS r(id, bytes, final)
		  WHERE s.session_id = r.id`, pq.Array(upIDs), pq.Array(upBytes), pq.Array(upFinal)); err != nil {
		return err
	}
	if len(usage) == 0 {
		return nil
	}

	var entIDs, nodeIDs, customers []string
	var bytes, spent []int64
	for k, n := range usage {
		entIDs, nodeIDs, bytes = append(entIDs, k.enterpriseID), append(nodeIDs, k.nodeID), append(bytes, n)
	}
	for id, n := range perCustomer {
		customers, spent = append(customers, id), append(spent, n)
	}
	// Bytes are charged at the price their credit was reserved at. The
	// partial index only covers unbooked rows, so bytes that arrive after a
	// period was booked open a new row instead of changing a booked one.
	if _, err := tx.Exec(
		`INSERT INTO usage_hourly (enterprise_client_id, node_id, hour, customer_price, node_price, bytes)
		 SELECT u.ent, u.node, date_bin($5::interval, now(), 'epoch'),
		        COALESCE(l.customer_price, $6), COALESCE(l.node_price, $7), u.bytes
		   FROM unnest($1::uuid[], $2::uuid[], $3::bigint[]) AS u(ent, node, bytes)
		   LEFT JOIN credit_leases l ON l.enterprise_client_id = u.ent AND l.gateway_id = $4
		  ORDER BY u.ent, u.node
		 ON CONFLICT (enterprise_client_id, node_id, hour, customer_price, node_price) WHERE booked_at IS NULL
		 DO UPDATE SET bytes = usage_hourly.bytes + EXCLUDED.bytes`,
		pq.Array(entIDs), pq.Array(nodeIDs), pq.Array(bytes), gatewayID, periodSQL(),
		int64(customerPriceMinorPerGiB), int64(earningRateMinorPerGiB)); err != nil {
		return err
	}
	_, err = tx.Exec(
		`UPDATE credit_leases l SET unused_bytes = GREATEST(0, l.unused_bytes - r.bytes)
		   FROM unnest($1::uuid[], $2::bigint[]) AS r(ent, bytes)
		  WHERE l.enterprise_client_id = r.ent AND l.gateway_id = $3`,
		pq.Array(customers), pq.Array(spent), gatewayID)
	return err
}

func periodSQL() string { return fmt.Sprintf("%d seconds", int(usageBookingPeriod.Seconds())) }

// Reasons a customer gets no lease. The gateway turns them into statuses.
const (
	refusedNoCredit    = "no_credit"
	refusedDailyLimit  = "daily_limit"
	refusedNotApproved = "not_approved"
)

// errNoLease means a gateway tried to relay without reserving credit first.
var errNoLease = errors.New("the gateway holds no credit lease for this customer")

type Lease struct {
	// RemainingBytes may be relayed on top of what the gateway has reported.
	RemainingBytes int64 `json:"remaining_bytes"`
	// Full means credit and the daily limit allowed the largest lease, so
	// asking again before it is used up makes sense.
	Full         bool   `json:"full"`
	ValidSeconds int    `json:"valid_seconds"`
	Refusal      string `json:"refusal,omitempty"`
}

// startOfDayLagos is midnight in Lagos: UTC+1 all year.
const startOfDayLagos = `(date_trunc('day', now() AT TIME ZONE INTERVAL '1 hour') AT TIME ZONE INTERVAL '1 hour')`

// unbookedCost is what a customer owes for usage not in the ledger yet,
// rounded up per row so that credit reserved against it is never short.
const unbookedCost = `COALESCE((SELECT SUM(CEIL(u.bytes::numeric * u.customer_price / 1073741824)) FROM usage_hourly u
	WHERE u.enterprise_client_id = enterprise_clients.id AND u.booked_at IS NULL), 0)::bigint`

const usedToday = `COALESCE((SELECT SUM(u.bytes) FROM usage_hourly u
	WHERE u.enterprise_client_id = enterprise_clients.id AND u.hour >= ` + startOfDayLagos + `), 0)::bigint`

// RenewLease replaces a gateway's lease for one customer. What is available
// is the ledger balance, less usage not yet booked, less what other gateways
// hold. The account lock keeps two gateways, or a booking, from counting the
// same credit twice.
func (s *Store) RenewLease(gatewayID, enterpriseID string) (*Lease, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	account := customerAccount(enterpriseID)
	if err := lockAccount(tx, account); err != nil {
		return nil, err
	}
	balance, err := balanceTx(tx, account)
	if err != nil {
		return nil, err
	}
	// One statement, so that usage moving from a lease to usage_hourly
	// meanwhile is seen in exactly one of them.
	var kybStatus string
	var dailyGiB, unbooked, today, leasedCost, leasedBytes int64
	err = tx.QueryRow(
		`SELECT kyb_status, rate_limit_gb_daily, `+unbookedCost+`, `+usedToday+`,
		        COALESCE(o.cost, 0)::bigint, COALESCE(o.bytes, 0)::bigint
		   FROM enterprise_clients,
		        LATERAL (SELECT SUM(CEIL(unused_bytes::numeric * customer_price / 1073741824)) AS cost, SUM(unused_bytes) AS bytes
		                   FROM credit_leases l
		                  WHERE l.enterprise_client_id = enterprise_clients.id AND l.gateway_id <> $2 AND l.expires_at > now()) o
		  WHERE id = $1`, enterpriseID, gatewayID).
		Scan(&kybStatus, &dailyGiB, &unbooked, &today, &leasedCost, &leasedBytes)
	if errors.Is(err, sql.ErrNoRows) || isPQCode(err, "22P02") {
		return nil, errEnterpriseUnknown
	}
	if err != nil {
		return nil, err
	}

	lease := &Lease{ValidSeconds: int(leaseTTL.Seconds())}
	affordable := bytesForCredit(balance-unbooked-leasedCost, customerPriceMinorPerGiB, leaseMaxBytes)
	allowed := max(0, dailyGiB*bytesPerGiB-today-leasedBytes)
	switch {
	case kybStatus != "approved":
		lease.Refusal = refusedNotApproved
	case allowed == 0:
		lease.Refusal = refusedDailyLimit
	case affordable == 0:
		lease.Refusal = refusedNoCredit
	default:
		lease.RemainingBytes = min(affordable, allowed)
		lease.Full = lease.RemainingBytes == leaseMaxBytes
	}
	if _, err := tx.Exec(
		`INSERT INTO credit_leases (enterprise_client_id, gateway_id, unused_bytes, customer_price, node_price, expires_at)
		 VALUES ($1, $2, $3, $4, $5, now() + make_interval(secs => $6))
		 ON CONFLICT (enterprise_client_id, gateway_id) DO UPDATE
		    SET unused_bytes = EXCLUDED.unused_bytes, customer_price = EXCLUDED.customer_price,
		        node_price = EXCLUDED.node_price, expires_at = EXCLUDED.expires_at`,
		enterpriseID, gatewayID, lease.RemainingBytes, int64(customerPriceMinorPerGiB), int64(earningRateMinorPerGiB),
		lease.ValidSeconds); err != nil {
		return nil, err
	}
	return lease, tx.Commit()
}

// ReleaseLeases returns everything a gateway still holds, when it stops.
func (s *Store) ReleaseLeases(gatewayID string) error {
	_, err := s.db.Exec(`DELETE FROM credit_leases WHERE gateway_id = $1`, gatewayID)
	return err
}

// minBookingMinorUnits (one naira) is the smallest charge worth a booking.
// Bookings round down to whole kobo, so many tiny ones would relay a good
// share of small requests for free. Smaller amounts wait for more traffic;
// meanwhile they still count against the customer's credit.
const minBookingMinorUnits = 100

// BookUsage is the only place bytes become money. It turns one usage row
// into one ledger group: the customer pays, the node owner earns, and the
// platform keeps the difference. Running it twice changes nothing: the row
// is locked and marked, and the ledger reference is unique.
func (s *Store) BookUsage(usageID int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var enterpriseID, ownerID string
	if err := tx.QueryRow(
		`SELECT u.enterprise_client_id, n.user_id FROM usage_hourly u JOIN nodes n ON n.id = u.node_id WHERE u.id = $1`,
		usageID).Scan(&enterpriseID, &ownerID); err != nil {
		return err
	}
	// Accounts before the row, the same order as everywhere else.
	if err := lockAccounts(tx, customerAccount(enterpriseID), ownerID); err != nil {
		return err
	}
	var bytes, customerPrice, nodePrice int64
	var hour time.Time
	err = tx.QueryRow(
		`SELECT bytes, customer_price, node_price, hour FROM usage_hourly WHERE id = $1 AND booked_at IS NULL FOR UPDATE`,
		usageID).Scan(&bytes, &customerPrice, &nodePrice, &hour)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // already booked
	}
	if err != nil {
		return err
	}
	charged := creditForBytes(uint64(bytes), uint64(customerPrice))
	earned := creditForBytes(uint64(bytes), uint64(nodePrice))
	if charged < minBookingMinorUnits {
		// Move the bytes to the pair's next open row, or wait until it has one.
		res, err := tx.Exec(
			`UPDATE usage_hourly n SET bytes = n.bytes + $2
			  WHERE n.id = (SELECT m.id FROM usage_hourly m JOIN usage_hourly o ON o.id = $1
			                 WHERE m.enterprise_client_id = o.enterprise_client_id AND m.node_id = o.node_id
			                   AND m.customer_price = o.customer_price AND m.node_price = o.node_price
			                   AND m.booked_at IS NULL AND m.hour > o.hour ORDER BY m.hour LIMIT 1)`, usageID, bytes)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		if _, err := tx.Exec(`DELETE FROM usage_hourly WHERE id = $1`, usageID); err != nil {
			return err
		}
		return tx.Commit()
	}
	if err := bookGroup(tx, "usage", fmt.Sprint(usageID),
		entry{customerLeg(enterpriseID), "debit", charged},
		entry{userLeg(ownerID), "credit", earned},
		entry{platformRevenueLeg, "credit", charged - earned}); err != nil {
		return err
	}
	if _, err := tx.Exec(
		`UPDATE usage_hourly SET booked_at = now(), charged_minor_units = $2, earned_minor_units = $3 WHERE id = $1`,
		usageID, charged, earned); err != nil {
		return err
	}
	return tx.Commit()
}

// bookFinishedUsage books every row whose period is over, oldest first,
// except small ones with nothing newer to join (see minBookingMinorUnits).
// One row that fails is logged and left for the next pass.
func (s *Store) bookFinishedUsage() (booked int, err error) {
	rows, err := s.db.Query(
		`SELECT u.id FROM usage_hourly u
		  WHERE u.booked_at IS NULL AND u.hour < date_bin($1::interval, now(), 'epoch')
		    AND (u.bytes::numeric * u.customer_price >= $2::numeric * 1073741824
		         OR EXISTS (SELECT 1 FROM usage_hourly m
		                     WHERE m.enterprise_client_id = u.enterprise_client_id AND m.node_id = u.node_id
		                       AND m.customer_price = u.customer_price AND m.node_price = u.node_price
		                       AND m.booked_at IS NULL AND m.hour > u.hour))
		  ORDER BY u.hour, u.id`,
		periodSQL(), minBookingMinorUnits)
	if err != nil {
		return 0, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, id := range ids {
		if err := s.BookUsage(id); err != nil {
			log.Printf("booking usage %d failed, will retry: %v", id, err)
			continue
		}
		booked++
	}
	return booked, nil
}

// PendingEarnings is what a node owner has earned but not been booked yet.
// It can't be withdrawn: payouts only look at the ledger balance.
func (s *Store) PendingEarnings(userID string) (int64, error) {
	var pending int64
	err := s.db.QueryRow(
		`SELECT COALESCE(SUM(FLOOR(u.bytes::numeric * u.node_price / 1073741824)), 0)::bigint
		   FROM usage_hourly u JOIN nodes n ON n.id = u.node_id
		  WHERE n.user_id = $1 AND u.booked_at IS NULL`, userID).Scan(&pending)
	return pending, err
}

// handleRelayUsage is the gateway's one metering call: session totals, then
// leases for the customers it asks about.
func handleRelayUsage(w http.ResponseWriter, r *http.Request) {
	var req struct {
		GatewayID string
		Sessions  []SessionTotal
		Leases    []string // enterprise ids
		Release   bool     // the gateway is stopping
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	if req.GatewayID == "" || len(req.GatewayID) > 64 {
		writeJSON(w, 400, map[string]string{"error": "GatewayID must be 1 to 64 characters"})
		return
	}
	if len(req.Sessions) > 0 {
		if err := store.RecordUsage(req.GatewayID, req.Sessions); err != nil {
			if errors.Is(err, errValidation) {
				writeJSON(w, 400, map[string]string{"error": err.Error()})
				return
			}
			writeRelayError(w, "usage report", err)
			return
		}
	}
	leases := map[string]*Lease{}
	sort.Strings(req.Leases)
	for _, id := range req.Leases {
		lease, err := store.RenewLease(req.GatewayID, id)
		if err != nil {
			// The usage above is stored; only this customer has to ask again.
			log.Printf("lease for customer %s failed: %v", id, err)
			continue
		}
		leases[id] = lease
	}
	if req.Release {
		if err := store.ReleaseLeases(req.GatewayID); err != nil {
			writeRelayError(w, "lease release", err)
			return
		}
	}
	writeJSON(w, 200, map[string]any{"leases": leases})
}
