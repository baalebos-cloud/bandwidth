package main

// Integration tests for the money paths, against a real Postgres.
// They run when TEST_DATABASE_URL points at a disposable database
// (migrations are applied automatically) and are skipped otherwise.
//
//   TEST_DATABASE_URL=postgres://...:5432/bandwidth_test?sslmode=disable go test ./...

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"
)

func testStore(t *testing.T) *Store {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping database integration test")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(40)
	m, err := newMigrator(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Up(); err != nil && err.Error() != "no change" {
		t.Fatal(err)
	}
	testHookAfterBalanceCheck = func() { time.Sleep(20 * time.Millisecond) }
	t.Cleanup(func() { testHookAfterBalanceCheck = func() {} })
	// Scoring is fail-open; point it at a closed port so tests don't depend on it.
	fraudServiceURL = "http://127.0.0.1:1"
	return &Store{db: db}
}

// fundedUser creates a user with a node and one booked session that
// earned `earn` minor units, and returns the user id.
func fundedUser(t *testing.T, s *Store, earnGiB uint64) (userID, nodeID string) {
	t.Helper()
	userID = "test_user_" + randomHex(6)
	if _, err := s.db.Exec(`INSERT INTO users (id, country_code) VALUES ($1, 'NGA')`, userID); err != nil {
		t.Fatal(err)
	}
	node, err := s.RegisterNode(userID, "fp-"+randomHex(4), "")
	if err != nil {
		t.Fatal(err)
	}
	nodeID = node.ID
	if earnGiB > 0 {
		sess := newApprovedSession(t, s, nodeID)
		if err := s.FinalizeSession(sess, earnGiB*bytesPerGiB, earnGiB*bytesPerGiB); err != nil {
			t.Fatal(err)
		}
		bookAll(t, s)
	}
	return userID, nodeID
}

func mustRegisterEnterprise(t *testing.T, s *Store, name string) *EnterpriseClient {
	t.Helper()
	ent, err := s.RegisterEnterpriseClient(name, "testing", "test-"+randomHex(4))
	if err != nil {
		t.Fatal(err)
	}
	return ent
}

// newApprovedSession opens a session for a new customer with ample credit.
func newApprovedSession(t *testing.T, s *Store, nodeID string) string {
	t.Helper()
	customer := approvedCustomer(t, s)
	if _, err := s.TopUpCustomer(customer, 100_000_000, "TEST-"+randomHex(8), ""); err != nil {
		t.Fatal(err)
	}
	sess, err := s.CreateSession(nodeID, customer)
	if err != nil {
		t.Fatal(err)
	}
	return sess.SessionID
}

func TestFinalizeIsIdempotentUnderConcurrency(t *testing.T) {
	s := testStore(t)
	userID, nodeID := fundedUser(t, s, 0)
	sessionID := newApprovedSession(t, s, nodeID)

	var wg sync.WaitGroup
	var mu sync.Mutex
	okCount, dupCount := 0, 0
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := s.FinalizeSession(sessionID, bytesPerGiB, bytesPerGiB)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				okCount++
			case errors.Is(err, errSessionAlreadyFinalized):
				dupCount++
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	wg.Wait()
	if okCount != 1 || dupCount != 9 {
		t.Fatalf("want 1 finalize + 9 already-finalized, got %d + %d", okCount, dupCount)
	}
	bookAll(t, s)
	if got, want := mustBalance(t, s, userID), int64(earningRateMinorPerGiB); got != want {
		t.Fatalf("balance %d, want exactly one credit of %d", got, want)
	}
}

func TestZeroByteSessionCreditsNothing(t *testing.T) {
	s := testStore(t)
	userID, nodeID := fundedUser(t, s, 0)
	err := s.FinalizeSession(newApprovedSession(t, s, nodeID), 0, 0)
	bookAll(t, s)
	if err != nil || mustBalance(t, s, userID) != 0 {
		t.Fatalf("err=%v balance=%d; a 0-byte session must earn nothing", err, mustBalance(t, s, userID))
	}
}

func TestSessionTokenAdmitsOneConnection(t *testing.T) {
	s := testStore(t)
	_, nodeID := fundedUser(t, s, 0)
	ent := mustRegisterEnterprise(t, s, "Claim Co")
	s.ApproveEnterpriseClient(ent.ID)
	sess, err := s.CreateSession(nodeID, ent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if s.ClaimSession(sess.SessionID, "wrong-token") {
		t.Fatal("wrong token claimed the session")
	}
	if !s.ClaimSession(sess.SessionID, sess.RawToken()) {
		t.Fatal("first claim with the right token failed")
	}
	if s.ClaimSession(sess.SessionID, sess.RawToken()) {
		t.Fatal("second connection with the same token was admitted")
	}
}

func TestConcurrentPayoutsCannotOverdraw(t *testing.T) {
	s := testStore(t)
	userID, _ := fundedUser(t, s, 1) // balance = one GiB of earnings
	bal := mustBalance(t, s, userID)
	amount := bal*2/3 + 1 // only one of these fits

	var wg sync.WaitGroup
	var mu sync.Mutex
	created, refused := 0, 0
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, ok, err := s.CreatePayout(CreatePayoutInput{UserID: userID, IdempotencyKey: fmt.Sprintf("k%d", i), Rail: "vtu", Amount: amount})
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil && ok:
				created++
			case errors.Is(err, errInsufficientBalance):
				refused++
			default:
				t.Errorf("unexpected: ok=%v err=%v", ok, err)
			}
		}(i)
	}
	wg.Wait()
	if created != 1 || refused != 19 {
		t.Fatalf("want 1 created + 19 refused, got %d + %d", created, refused)
	}
	if got := mustBalance(t, s, userID); got != bal-amount || got < 0 {
		t.Fatalf("balance %d, want %d", got, bal-amount)
	}
}

func TestLegacyReserveCannotOverdraw(t *testing.T) {
	s := testStore(t)
	userID, _ := fundedUser(t, s, 1)
	bal := mustBalance(t, s, userID)
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := s.ReserveForPayout(userID, bal, fmt.Sprintf("legacy-%s-%d", userID, i)); err == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if ok != 1 || mustBalance(t, s, userID) != 0 {
		t.Fatalf("%d reservations of the full balance succeeded, balance now %d", ok, mustBalance(t, s, userID))
	}
}

func TestLegacyReverseOnlyOncePerReservation(t *testing.T) {
	s := testStore(t)
	userID, _ := fundedUser(t, s, 1)
	bal := mustBalance(t, s, userID)
	ref := "legacy-rev-" + randomHex(4)
	if err := s.ReverseForPayout(userID, 10, "never-reserved-"+randomHex(4)); err == nil {
		t.Fatal("reversal without a reservation succeeded (would create money)")
	}
	if err := s.ReserveForPayout(userID, 100, ref); err != nil {
		t.Fatal(err)
	}
	if err := s.ReverseForPayout(userID, 999, ref); err == nil {
		t.Fatal("reversal of a different amount succeeded")
	}
	if err := s.ReverseForPayout(userID, 100, ref); err != nil {
		t.Fatal(err)
	}
	if err := s.ReverseForPayout(userID, 100, ref); !errors.Is(err, errDuplicateBooking) {
		t.Fatalf("second reversal: want errDuplicateBooking, got %v", err)
	}
	if got := mustBalance(t, s, userID); got != bal {
		t.Fatalf("balance %d, want original %d", got, bal)
	}
}

func TestPayoutIdempotencyKey(t *testing.T) {
	s := testStore(t)
	userID, _ := fundedUser(t, s, 1)
	bal := mustBalance(t, s, userID)
	in := CreatePayoutInput{UserID: userID, IdempotencyKey: "same-key", Rail: "vtu", Phone: "08030000000", Network: "MTN", Amount: 500}
	p1, created1, err := s.CreatePayout(in)
	if err != nil || !created1 {
		t.Fatal(err)
	}
	p2, created2, err := s.CreatePayout(in)
	if err != nil || created2 || p2.ID != p1.ID {
		t.Fatalf("replay: created=%v id=%s err=%v (want original %s)", created2, p2.ID, err, p1.ID)
	}
	if got := mustBalance(t, s, userID); got != bal-500 {
		t.Fatalf("replay reserved twice: balance %d", got)
	}
	in.Amount = 600
	if _, _, err := s.CreatePayout(in); !errors.Is(err, errIdempotencyReuse) {
		t.Fatalf("key reuse with different amount: want errIdempotencyReuse, got %v", err)
	}
}

func TestPayoutTransitionsMoveMoneyExactlyOnce(t *testing.T) {
	s := testStore(t)
	userID, _ := fundedUser(t, s, 1)
	bal := mustBalance(t, s, userID)

	// failed: funds return once, and only once.
	pf, _, _ := s.CreatePayout(CreatePayoutInput{UserID: userID, IdempotencyKey: "f", Rail: "vtu", Amount: 300})
	if _, err := s.TransitionPayout(TransitionInput{ID: pf.ID, From: "reserved", To: "submitted", Provider: "p1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TransitionPayout(TransitionInput{ID: pf.ID, From: "submitted", To: "failed", Note: "rejected"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TransitionPayout(TransitionInput{ID: pf.ID, From: "submitted", To: "failed"}); !errors.Is(err, errPayoutTransition) {
		t.Fatalf("second failure transition: want errPayoutTransition, got %v", err)
	}
	if got := mustBalance(t, s, userID); got != bal {
		t.Fatalf("after failed payout balance %d, want %d", got, bal)
	}

	// needs_review holds funds; resolving to success settles once and can't then be reversed.
	ps, _, _ := s.CreatePayout(CreatePayoutInput{UserID: userID, IdempotencyKey: "s", Rail: "vtu", Amount: 400})
	s.TransitionPayout(TransitionInput{ID: ps.ID, From: "reserved", To: "submitted"})
	if _, err := s.TransitionPayout(TransitionInput{ID: ps.ID, From: "submitted", To: "needs_review", Note: "provider pending"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TransitionPayout(TransitionInput{ID: ps.ID, From: "needs_review", To: "success", ProviderReference: "ref"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TransitionPayout(TransitionInput{ID: ps.ID, From: "needs_review", To: "failed"}); !errors.Is(err, errPayoutTransition) {
		t.Fatalf("refund after success: want errPayoutTransition, got %v", err)
	}
	if _, err := s.TransitionPayout(TransitionInput{ID: ps.ID, From: "success", To: "failed"}); err == nil {
		t.Fatal("success -> failed must not be an allowed edge")
	}
	if got := mustBalance(t, s, userID); got != bal-400 {
		t.Fatalf("after successful payout balance %d, want %d", got, bal-400)
	}

	report, err := runReconciliation(s.db)
	if err != nil {
		t.Fatal(err)
	}
	if !report.OK {
		t.Fatalf("reconciliation found violations: %+v", report.Checks)
	}
}
