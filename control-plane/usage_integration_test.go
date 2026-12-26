package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// bookAllErr books every open usage row, including the current period's.
func bookAllErr(s *Store) error {
	rows, err := s.db.Query(`SELECT id FROM usage_hourly WHERE booked_at IS NULL`)
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	for _, id := range ids {
		if err := s.BookUsage(id); err != nil {
			return err
		}
	}
	return rows.Err()
}

func bookAll(t *testing.T, s *Store) {
	t.Helper()
	if err := bookAllErr(s); err != nil {
		t.Fatal(err)
	}
}

// meteredCustomer is an approved customer holding credit (kobo), with a node
// belonging to someone else and an active session on it.
func meteredCustomer(t *testing.T, s *Store, credit int64) (customer, owner, sessionID string) {
	t.Helper()
	owner, nodeID := fundedUser(t, s, 0)
	customer = approvedCustomer(t, s)
	if credit > 0 {
		if _, err := s.TopUpCustomer(customer, credit, "METER-"+randomHex(8), ""); err != nil {
			t.Fatal(err)
		}
	}
	sess, err := s.CreateSession(nodeID, customer)
	if err != nil {
		t.Fatal(err)
	}
	if !s.ClaimSession(sess.SessionID, sess.RawToken()) {
		t.Fatal("claim failed")
	}
	return customer, owner, sess.SessionID
}

func mustReport(t *testing.T, s *Store, gateway, session string, total uint64) {
	t.Helper()
	if err := s.RecordUsage(gateway, []SessionTotal{{SessionID: session, Bytes: total}}); err != nil {
		t.Fatal(err)
	}
}

func mustLease(t *testing.T, s *Store, gateway, customer string) *Lease {
	t.Helper()
	l, err := s.RenewLease(gateway, customer)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func mustReconcile(t *testing.T, s *Store) {
	t.Helper()
	report, err := runReconciliation(s.db)
	if err != nil {
		t.Fatal(err)
	}
	if !report.OK {
		t.Fatalf("reconciliation found violations: %+v", report.Checks)
	}
}

func TestUsageChargesCustomerAndPaysOwnerOnce(t *testing.T) {
	s := testStore(t)
	customer, owner, session := meteredCustomer(t, s, 1_500_000)
	var before int64
	before = fullBalance(t, s, accountPlatformRevenue)

	// Repeated, late and concurrent reports of the same running total.
	var wg sync.WaitGroup
	for _, total := range []uint64{4, 10, 10, 7, 10, 1} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.RecordUsage("gw", []SessionTotal{{SessionID: session, Bytes: total * bytesPerGiB}}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()

	c, _ := s.GetEnterpriseClient(customer)
	if c.CreditMinorUnits != 500_000 || c.UsedTodayBytes != 10*bytesPerGiB {
		t.Fatalf("before booking the customer sees %+v, want 500000 left and 10 GiB used", c)
	}
	if p, err := s.PendingEarnings(owner); err != nil || p != 400_000 || mustBalance(t, s, owner) != 0 {
		t.Fatalf("pending %d (%v), balance %d; want 400000 and 0", p, err, mustBalance(t, s, owner))
	}
	if _, _, err := s.CreatePayout(CreatePayoutInput{UserID: owner, IdempotencyKey: "pending", Rail: "vtu", Amount: 1}); !errors.Is(err, errInsufficientBalance) {
		t.Fatalf("pending earnings could be withdrawn: %v", err)
	}

	// Several workers at once.
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := bookAllErr(s); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if got := mustBalance(t, s, customerAccount(customer)); got != 500_000 {
		t.Errorf("customer has %d left, want 500000", got)
	}
	if got := mustBalance(t, s, owner); got != 400_000 {
		t.Errorf("owner earned %d, want 400000", got)
	}
	if got := fullBalance(t, s, accountPlatformRevenue) - before; got != 600_000 {
		t.Errorf("platform kept %d, want 600000", got)
	}
	if p, _ := s.PendingEarnings(owner); p != 0 {
		t.Errorf("%d still pending after booking", p)
	}

	// More bytes in a period that is already booked are still charged, once.
	mustReport(t, s, "gw", session, 11*bytesPerGiB)
	mustReport(t, s, "gw", session, 11*bytesPerGiB)
	bookAll(t, s)
	if got := mustBalance(t, s, customerAccount(customer)); got != 400_000 {
		t.Errorf("customer has %d left after one more GiB, want 400000", got)
	}
	mustReconcile(t, s)
}

func TestReportsRaceWithBooking(t *testing.T) {
	s := testStore(t)
	customer, owner, session := meteredCustomer(t, s, 10_000_000)
	stop := make(chan struct{})
	var booker sync.WaitGroup
	booker.Add(1)
	go func() {
		defer booker.Done()
		for {
			select {
			case <-stop:
				return
			default:
				if err := bookAllErr(s); err != nil {
					t.Error(err)
					return
				}
			}
		}
	}()
	const step = bytesPerGiB / 4 // whole kobo amounts, so nothing is rounded
	for i := uint64(1); i <= 100; i++ {
		mustReport(t, s, "gw", session, i*step)
	}
	close(stop)
	booker.Wait()
	bookAll(t, s)
	if got := mustBalance(t, s, customerAccount(customer)); got != 10_000_000-25*100_000 {
		t.Errorf("customer has %d left, want %d", got, 10_000_000-25*100_000)
	}
	if got := mustBalance(t, s, owner); got != 25*40_000 {
		t.Errorf("owner earned %d, want %d", got, 25*40_000)
	}
	mustReconcile(t, s)
}

func TestLeasesNeverPromiseTheSameCreditTwice(t *testing.T) {
	s := testStore(t)
	customer, _, session := meteredCustomer(t, s, 250_000) // 2.5 GiB

	// Ten gateways ask at once.
	var wg sync.WaitGroup
	var mu sync.Mutex
	var total int64
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			l, err := s.RenewLease("gw-"+string(rune('a'+i)), customer)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			total += l.RemainingBytes
			mu.Unlock()
		}()
	}
	wg.Wait()
	if total > 5*bytesPerGiB/2 || total < 5*bytesPerGiB/2-10 {
		t.Fatalf("leases promise %d bytes, the credit pays for %d", total, 5*bytesPerGiB/2)
	}
	if l := mustLease(t, s, "gw-late", customer); l.Refusal != refusedNoCredit {
		t.Fatalf("an eleventh gateway got %+v", l)
	}

	// Renewing replaces a gateway's own lease; it does not add to it.
	s.db.Exec(`DELETE FROM credit_leases WHERE enterprise_client_id = $1`, customer)
	for i := 0; i < 3; i++ {
		if l := mustLease(t, s, "gw-a", customer); l.RemainingBytes != bytesPerGiB || !l.Full {
			t.Fatalf("renewal %d: %+v", i, l)
		}
	}
	// Usage counts before it is booked, and a crashed gateway's lease frees
	// its credit once it expires.
	mustReport(t, s, "gw-a", session, bytesPerGiB)
	if l := mustLease(t, s, "gw-a", customer); l.RemainingBytes != bytesPerGiB {
		t.Fatalf("second GiB: %+v", l)
	}
	if l := mustLease(t, s, "gw-b", customer); l.RemainingBytes != bytesPerGiB/2 || l.Full {
		t.Fatalf("other gateway: %+v, want the last half GiB", l)
	}
	s.db.Exec(`UPDATE credit_leases SET expires_at = now() WHERE gateway_id = 'gw-a' AND enterprise_client_id = $1`, customer)
	if l := mustLease(t, s, "gw-b", customer); l.RemainingBytes != bytesPerGiB {
		t.Fatalf("after the other lease expired: %+v", l)
	}
	mustReport(t, s, "gw-b", session, 5*bytesPerGiB/2)
	if l := mustLease(t, s, "gw-b", customer); l.Refusal != refusedNoCredit || l.RemainingBytes != 0 {
		t.Fatalf("at zero credit: %+v", l)
	}
	bookAll(t, s)
	if got := mustBalance(t, s, customerAccount(customer)); got != 0 {
		t.Fatalf("customer ends at %d, want exactly 0", got)
	}
}

// Rounding must never take a customer below zero, however the last bytes
// are split over reports and nodes.
func TestSpendingToZeroNeverGoesBelow(t *testing.T) {
	s := testStore(t)
	customer, _, first := meteredCustomer(t, s, 777) // about 8 MB
	_, otherNode := fundedUser(t, s, 0)
	second, err := s.CreateSession(otherNode, customer)
	if err != nil {
		t.Fatal(err)
	}
	totals := map[string]uint64{}
	for i := 0; ; i++ {
		l := mustLease(t, s, "gw", customer)
		if l.RemainingBytes == 0 {
			break
		}
		if i > 1000 {
			t.Fatal("credit never ran out")
		}
		id := []string{first, second.SessionID}[i%2]
		totals[id] += uint64(min(l.RemainingBytes, 177_777))
		mustReport(t, s, "gw", id, totals[id])
		if i%5 == 0 {
			bookAll(t, s)
		}
	}
	bookAll(t, s)
	if got := mustBalance(t, s, customerAccount(customer)); got < 0 {
		t.Fatalf("customer ends at %d", got)
	}
	if c, _ := s.GetEnterpriseClient(customer); c.CreditMinorUnits > 1 {
		t.Fatalf("customer was cut off with %d left", c.CreditMinorUnits)
	}
	mustReconcile(t, s)
}

// Small requests spread over many hours are charged once they add up,
// instead of each being rounded down to nothing.
func TestSmallUsageAddsUpAcrossPeriods(t *testing.T) {
	s := testStore(t)
	customer, owner, session := meteredCustomer(t, s, 1_000_000)
	const small = 9_000 // bytes: under one kobo
	for i := uint64(1); i <= 200; i++ {
		mustReport(t, s, "gw", session, i*small)
		if _, err := s.db.Exec(`UPDATE usage_hourly SET hour = now() - make_interval(hours => $2) WHERE enterprise_client_id = $1 AND booked_at IS NULL AND hour > now() - interval '2 hours'`, customer, 300-int(i)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.bookFinishedUsage(); err != nil {
			t.Fatal(err)
		}
	}
	bookAll(t, s)
	charged := 1_000_000 - mustBalance(t, s, customerAccount(customer))
	exact := creditForBytes(200*small, 100_000)
	c, _ := s.GetEnterpriseClient(customer)
	if charged < 100 || 1_000_000-c.CreditMinorUnits < exact-2 {
		t.Fatalf("charged %d and %d in total for traffic worth %d", charged, 1_000_000-c.CreditMinorUnits, exact)
	}
	if mustBalance(t, s, owner) < charged*2/5-1 {
		t.Fatalf("owner earned %d of %d charged", mustBalance(t, s, owner), charged)
	}
	mustReconcile(t, s)
}

func TestDailyLimitAndApprovalStopLeases(t *testing.T) {
	s := testStore(t)
	customer, _, session := meteredCustomer(t, s, 10_000_000)
	s.db.Exec(`UPDATE enterprise_clients SET rate_limit_gb_daily = 1 WHERE id = $1`, customer)
	mustReport(t, s, "gw", session, bytesPerGiB/4)
	if l := mustLease(t, s, "gw", customer); l.RemainingBytes != 3*bytesPerGiB/4 {
		t.Fatalf("lease %+v, want what the daily limit leaves", l)
	}
	mustReport(t, s, "gw", session, bytesPerGiB)
	if l := mustLease(t, s, "gw", customer); l.Refusal != refusedDailyLimit {
		t.Fatalf("over the daily limit: %+v", l)
	}
	bookAll(t, s) // booked usage still counts towards today
	if l := mustLease(t, s, "gw", customer); l.Refusal != refusedDailyLimit {
		t.Fatalf("after booking: %+v", l)
	}
	s.db.Exec(`UPDATE usage_hourly SET hour = hour - interval '1 day' WHERE enterprise_client_id = $1`, customer)
	if l := mustLease(t, s, "gw", customer); l.RemainingBytes != bytesPerGiB {
		t.Fatalf("the next day: %+v", l)
	}
	s.RejectEnterpriseClient(customer, "test")
	if l := mustLease(t, s, "gw", customer); l.Refusal != refusedNotApproved {
		t.Fatalf("rejected customer: %+v", l)
	}
	if _, err := s.RenewLease("gw", "nope"); !errors.Is(err, errEnterpriseUnknown) {
		t.Fatalf("unknown customer: %v", err)
	}
}

func TestUsageKeepsThePriceItWasReservedAt(t *testing.T) {
	s := testStore(t)
	customer, owner, session := meteredCustomer(t, s, 1_000_000)
	mustLease(t, s, "gw", customer)
	old := customerPriceMinorPerGiB
	customerPriceMinorPerGiB = 300_000
	t.Cleanup(func() { customerPriceMinorPerGiB = old })
	mustReport(t, s, "gw", session, bytesPerGiB) // leased at the old price
	mustLease(t, s, "gw", customer)
	mustReport(t, s, "gw", session, 2*bytesPerGiB) // at the new one
	bookAll(t, s)
	if got := mustBalance(t, s, customerAccount(customer)); got != 1_000_000-100_000-300_000 {
		t.Fatalf("customer has %d left, want 600000", got)
	}
	if got := mustBalance(t, s, owner); got != 80_000 {
		t.Fatalf("owner earned %d, want 80000", got)
	}
}

func TestAbandonedSessionKeepsItsBytesAndAcceptsLateOnes(t *testing.T) {
	s := testStore(t)
	customer, _, session := meteredCustomer(t, s, 1_000_000)
	mustReport(t, s, "gw", session, bytesPerGiB)
	status := func() (st string) {
		s.db.QueryRow(`SELECT status FROM bandwidth_sessions WHERE session_id = $1`, session).Scan(&st)
		return
	}
	if _, err := s.closeAbandonedSessions(); err != nil || status() != "active" {
		t.Fatalf("a session that just reported is %q, %v", status(), err)
	}
	s.db.Exec(`UPDATE bandwidth_sessions SET last_report_at = now() - interval '11 minutes' WHERE session_id = $1`, session)
	if _, err := s.closeAbandonedSessions(); err != nil || status() != "finalized" {
		t.Fatalf("an abandoned session is %q, %v", status(), err)
	}
	mustReport(t, s, "gw", session, 3*bytesPerGiB) // the gateway was only cut off
	bookAll(t, s)
	if got := mustBalance(t, s, customerAccount(customer)); got != 700_000 {
		t.Fatalf("customer has %d left, want 700000", got)
	}
	mustReconcile(t, s)
}

func TestOnlyFinishedPeriodsAreBooked(t *testing.T) {
	s := testStore(t)
	customer, _, session := meteredCustomer(t, s, 1_000_000)
	mustReport(t, s, "gw", session, bytesPerGiB)
	// Straddling an hour boundary would make this flaky.
	s.db.Exec(`UPDATE usage_hourly SET hour = now() WHERE enterprise_client_id = $1`, customer)
	if _, err := s.bookFinishedUsage(); err != nil || mustBalance(t, s, customerAccount(customer)) != 1_000_000 {
		t.Fatalf("the current period was booked (%v)", err)
	}
	s.db.Exec(`UPDATE usage_hourly SET hour = now() - interval '1 hour' WHERE enterprise_client_id = $1`, customer)
	if _, err := s.bookFinishedUsage(); err != nil || mustBalance(t, s, customerAccount(customer)) != 900_000 {
		t.Fatalf("a finished period was not booked (%v)", err)
	}
}

func TestReconciliationCatchesUsageProblems(t *testing.T) {
	s := testStore(t)
	_, _, session := meteredCustomer(t, s, 1_000_000)
	mustReport(t, s, "gw", session, bytesPerGiB)
	bookAll(t, s)
	for check, sql := range map[string][2]string{
		"usage_booked_wrongly": {
			`UPDATE usage_hourly u SET charged_minor_units = charged_minor_units + 1 FROM bandwidth_sessions s WHERE s.session_id = $1 AND u.node_id = s.node_id`,
			`UPDATE usage_hourly u SET charged_minor_units = charged_minor_units - 1 FROM bandwidth_sessions s WHERE s.session_id = $1 AND u.node_id = s.node_id`},
		"metered_bytes_mismatch": {
			`UPDATE bandwidth_sessions SET gateway_confirmed_bytes = gateway_confirmed_bytes + 1 WHERE session_id = $1`,
			`UPDATE bandwidth_sessions SET gateway_confirmed_bytes = gateway_confirmed_bytes - 1 WHERE session_id = $1`},
	} {
		if _, err := s.db.Exec(sql[0], session); err != nil {
			t.Fatal(err)
		}
		found := violations(t, s, check)
		if _, err := s.db.Exec(sql[1], session); err != nil {
			t.Fatal(err)
		}
		if len(found) != 1 {
			t.Errorf("%s reported %v, want one row", check, found)
		}
	}
	mustReconcile(t, s)
}

func TestScoringIsFailOpenAndLowersTrustOnce(t *testing.T) {
	s := testStore(t)
	customer, owner, session := meteredCustomer(t, s, 1_000_000)
	if err := s.FinalizeSession(session, bytesPerGiB, bytesPerGiB); err != nil {
		t.Fatal(err)
	}
	// The scorer is unreachable in tests: money must move all the same.
	bookAll(t, s)
	if err := s.scoreFinishedSessions(context.Background()); err != nil {
		t.Fatal(err)
	}
	if mustBalance(t, s, owner) != 40_000 || mustBalance(t, s, customerAccount(customer)) != 900_000 {
		t.Fatal("booking did not go through without the fraud service")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"score": 0.9, "flagged": true, "model_version": "test"})
	}))
	defer srv.Close()
	fraudServiceURL = srv.URL
	var trustBefore, trust float64
	const q = `SELECT n.trust_score FROM nodes n JOIN bandwidth_sessions s ON s.node_id = n.id WHERE s.session_id = $1`
	s.db.QueryRow(q, session).Scan(&trustBefore)
	for i := 0; i < 2; i++ {
		if err := s.scoreFinishedSessions(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	s.db.QueryRow(q, session).Scan(&trust)
	if trust != trustBefore-15 {
		t.Fatalf("trust went from %v to %v, want one drop of 15", trustBefore, trust)
	}
}

func TestUsageSurvivesMigrationRollback(t *testing.T) {
	s := testStore(t)
	customer, _, session := meteredCustomer(t, s, 1_000_000)
	mustReport(t, s, "gw", session, bytesPerGiB)
	m, err := newMigrator(s.db)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Migrate(6); err != nil {
		t.Fatal(err)
	}
	if err := m.Up(); err != nil {
		t.Fatal(err)
	}
	mustReport(t, s, "gw", session, bytesPerGiB)
	bookAll(t, s)
	if got := mustBalance(t, s, customerAccount(customer)); got != 900_000 {
		t.Fatalf("customer has %d left, want 900000", got)
	}
	mustReconcile(t, s)
}

func TestPricesAndUnits(t *testing.T) {
	if checkPrices(100, 100) == nil || checkPrices(99, 100) == nil || checkPrices(101, 100) != nil {
		t.Error("the customer price must be above the node's")
	}
	for _, c := range []struct{ amount, limit, want int64 }{
		{100_000, 1 << 40, bytesPerGiB}, {50_000, 1 << 40, bytesPerGiB / 2}, {1, 1 << 40, 10737},
		{0, 1 << 40, 0}, {-5, 1 << 40, 0}, {100_000, 10, 10}, {1 << 62, 1 << 40, 1 << 40},
	} {
		if got := bytesForCredit(c.amount, 100_000, c.limit); got != c.want {
			t.Errorf("bytesForCredit(%d, limit %d) = %d, want %d", c.amount, c.limit, got, c.want)
		}
	}
	if usageBookingPeriod != time.Hour {
		t.Errorf("default booking period is %v", usageBookingPeriod)
	}
}
