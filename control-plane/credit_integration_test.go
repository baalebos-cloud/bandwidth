package main

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func mustBalance(t *testing.T, s *Store, accountID string) int64 {
	t.Helper()
	bal, err := s.AccountBalance(accountID)
	if err != nil {
		t.Fatal(err)
	}
	return bal
}

// fullBalance adds up the whole ledger history, ignoring checkpoints.
func fullBalance(t *testing.T, s *Store, accountID string) (bal int64) {
	t.Helper()
	if err := s.db.QueryRow(
		`SELECT COALESCE(SUM(CASE WHEN direction='credit' THEN amount_minor_units ELSE -amount_minor_units END), 0)
		   FROM ledger_entries WHERE account_id = $1`, accountID).Scan(&bal); err != nil {
		t.Fatal(err)
	}
	return bal
}

func approvedCustomer(t *testing.T, s *Store) string {
	t.Helper()
	ent := mustRegisterEnterprise(t, s, "Credit Co "+randomHex(3))
	if err := s.ApproveEnterpriseClient(ent.ID); err != nil {
		t.Fatal(err)
	}
	return ent.ID
}

func violations(t *testing.T, s *Store, check string) []string {
	t.Helper()
	report, err := runReconciliation(s.db)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range report.Checks {
		if c.Name == check {
			return c.Sample
		}
	}
	t.Fatalf("no reconciliation check named %s", check)
	return nil
}

func TestBankReferenceIsCreditedOnce(t *testing.T) {
	s := testStore(t)
	a, b := approvedCustomer(t, s), approvedCustomer(t, s)
	ref := "trf " + randomHex(6)

	// The same transfer entered ten times at once, for two customers.
	var wg sync.WaitGroup
	var mu sync.Mutex
	booked := 0
	for i := 0; i < 10; i++ {
		id := a
		if i%2 == 1 {
			id = b
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			top, err := s.TopUpCustomer(id, 500_000, ref, "")
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				booked++
			} else if !errors.Is(err, errDuplicateTopUp) || top == nil {
				t.Errorf("unexpected result %v, %v", top, err)
			}
		}()
	}
	wg.Wait()
	if booked != 1 {
		t.Fatalf("one transfer was credited %d times", booked)
	}
	if total := mustBalance(t, s, customerAccount(a)) + mustBalance(t, s, customerAccount(b)); total != 500_000 {
		t.Fatalf("customers hold %d in total, want 500000", total)
	}
	// Typed differently, still the same transfer.
	if _, err := s.TopUpCustomer(a, 500_000, " T"+ref[1:4]+"  "+ref[4:]+" ", ""); !errors.Is(err, errDuplicateTopUp) {
		t.Fatalf("respaced reference: got %v, want a duplicate", err)
	}
}

func TestTopUpIsRefusedWithoutBookingAnything(t *testing.T) {
	s := testStore(t)
	ok := approvedCustomer(t, s)
	pending := mustRegisterEnterprise(t, s, "Pending Co").ID
	for name, c := range map[string]struct {
		id, ref string
		amount  int64
		want    error
	}{
		"not approved":     {pending, "REF-" + randomHex(4), 100, errEnterpriseNotApproved},
		"unknown customer": {"00000000-0000-0000-0000-000000000000", "REF-1234", 100, errEnterpriseUnknown},
		"malformed id":     {"nope", "REF-1234", 100, errEnterpriseUnknown},
		"zero amount":      {ok, "REF-1234", 0, errValidation},
		"negative amount":  {ok, "REF-1234", -5, errValidation},
		"absurd amount":    {ok, "REF-1234", maxTopUpMinorUnits + 1, errValidation},
		"blank reference":  {ok, "   ", 100, errValidation},
		"hidden character": {ok, "REF\u200b1234", 100, errValidation},
	} {
		if _, err := s.TopUpCustomer(c.id, c.amount, c.ref, ""); !errors.Is(err, c.want) {
			t.Errorf("%s: got %v, want %v", name, err, c.want)
		}
	}
	if bal := mustBalance(t, s, customerAccount(ok)); bal != 0 {
		t.Fatalf("refused top-ups left a balance of %d", bal)
	}
	if bal := mustBalance(t, s, customerAccount(pending)); bal != 0 {
		t.Fatalf("an unapproved customer holds %d", bal)
	}
}

func TestCustomerSeesOwnCreditAndTopUps(t *testing.T) {
	s := testStore(t)
	a, b := approvedCustomer(t, s), approvedCustomer(t, s)
	for i, id := range []string{a, a, b} {
		if _, err := s.TopUpCustomer(id, int64(1000*(i+1)), "OWN-"+randomHex(6), "internal"); err != nil {
			t.Fatal(err)
		}
	}
	c, ok := s.GetEnterpriseClient(a)
	if !ok || c.CreditMinorUnits != 3000 {
		t.Fatalf("customer shows %+v, want 3000 credit", c)
	}
	list, err := s.ListTopUps(a)
	if err != nil || len(list) != 2 || list[0].AmountMinorUnits != 2000 {
		t.Fatalf("top-ups %v, %v; want this customer's two, newest first", list, err)
	}
}

// Bookings, reservations and balance reads race on one wallet and one
// customer while checkpoints are saved constantly. A booking that skipped
// the account lock could commit an entry older than a saved checkpoint, and
// that entry would then be missing from the balance for ever.
func TestCheckpointedBalanceMatchesHistoryUnderConcurrency(t *testing.T) {
	s := testStore(t)
	old := checkpointAfterEntries
	checkpointAfterEntries = 1
	testHookAfterBalanceCheck = func() {}
	t.Cleanup(func() { checkpointAfterEntries = old })

	userID, nodeID := fundedUser(t, s, 5)
	customer := approvedCustomer(t, s)
	var sessions []string
	for i := 0; i < 40; i++ {
		sessions = append(sessions, newApprovedSession(t, s, nodeID))
	}

	stop := make(chan struct{})
	var readers, writers sync.WaitGroup
	for _, account := range []string{userID, customerAccount(customer)} {
		for i := 0; i < 3; i++ {
			readers.Add(1)
			go func() {
				defer readers.Done()
				for {
					select {
					case <-stop:
						return
					default:
						if _, err := s.AccountBalance(account); err != nil {
							t.Error(err)
							return
						}
					}
				}
			}()
		}
	}
	for w := 0; w < 8; w++ {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for i := w; i < len(sessions); i += 8 {
				if err := s.FinalizeSession(sessions[i], bytesPerGiB/4, bytesPerGiB/4); err != nil {
					t.Error(err)
				}
				if err := bookAllErr(s); err != nil {
					t.Error(err)
				}
				if err := s.ReserveForPayout(userID, 7, fmt.Sprintf("cp-%s-%d", userID, i)); err != nil {
					t.Error(err)
				}
				if _, err := s.TopUpCustomer(customer, int64(100+i), "CP-"+randomHex(8), ""); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	writers.Wait()
	close(stop)
	readers.Wait()

	for _, account := range []string{userID, customerAccount(customer)} {
		if got, want := mustBalance(t, s, account), fullBalance(t, s, account); got != want {
			t.Errorf("%s: checkpointed balance %d, full history %d", account, got, want)
		}
		var n int
		s.db.QueryRow(`SELECT COUNT(*) FROM account_checkpoints WHERE account_id = $1`, account).Scan(&n)
		if n != 1 {
			t.Errorf("%s has %d checkpoints; the test proved nothing", account, n)
		}
	}
	earned := (5 + int64(len(sessions))/4) * int64(earningRateMinorPerGiB)
	if got := mustBalance(t, s, userID); got != earned-7*int64(len(sessions)) {
		t.Errorf("wallet holds %d after concurrent bookings, want %d", got, earned-7*int64(len(sessions)))
	}
	if v := violations(t, s, "checkpoint_mismatch"); len(v) != 0 {
		t.Errorf("reconciliation reports %v", v)
	}

	// A checkpoint is only a cache: deleting it changes no balance.
	want := mustBalance(t, s, userID)
	if _, err := s.db.Exec(`DELETE FROM account_checkpoints WHERE account_id = $1`, userID); err != nil {
		t.Fatal(err)
	}
	if got := mustBalance(t, s, userID); got != want {
		t.Errorf("balance changed from %d to %d when its checkpoint was deleted", want, got)
	}
}

// The same hazard with the timing fixed: an older booking is still
// uncommitted when a newer one lands and a checkpoint is wanted.
func TestCheckpointWaitsForBookingInFlight(t *testing.T) {
	s := testStore(t)
	old := checkpointAfterEntries
	checkpointAfterEntries = 1
	t.Cleanup(func() { checkpointAfterEntries = old })
	account := customerAccount(approvedCustomer(t, s))
	leg := ledgerLeg{account, "customer_credit"}

	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := bookPair(tx, platformCashLeg, leg, 1, "test_older", account); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		tx, err := s.db.Begin()
		if err == nil {
			defer tx.Rollback()
			err = bookPair(tx, platformCashLeg, leg, 10, "test_newer", account)
		}
		if err == nil {
			err = tx.Commit()
		}
		if err == nil {
			err = s.checkpointAccount(account)
		}
		done <- err
	}()
	time.Sleep(200 * time.Millisecond)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := mustBalance(t, s, account); got != 11 {
		t.Fatalf("balance %d, want 11: a booking is missing from the checkpoint", got)
	}
	// These bookings have no top-up behind them; don't leave them for reconciliation.
	if _, err := s.db.Exec(`DELETE FROM ledger_entries WHERE reference_type IN ('test_older', 'test_newer') AND reference_id = $1`, account); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`DELETE FROM account_checkpoints WHERE account_id = $1`, account); err != nil {
		t.Fatal(err)
	}
}

func TestReconciliationCatchesCreditProblems(t *testing.T) {
	s := testStore(t)
	id := approvedCustomer(t, s)
	account := customerAccount(id)
	top, err := s.TopUpCustomer(id, 900, "REC-"+randomHex(6), "")
	if err != nil {
		t.Fatal(err)
	}
	// Each fault is made, detected and undone, leaving the database clean.
	for check, sql := range map[string][3]string{
		"topup_not_credited": {
			`UPDATE enterprise_topups SET amount_minor_units = 901 WHERE id = $1`,
			`UPDATE enterprise_topups SET amount_minor_units = 900 WHERE id = $1`, top.ID},
		"credit_without_topup": {
			`UPDATE ledger_entries SET reference_type = 'gift' WHERE reference_id = $1`,
			`UPDATE ledger_entries SET reference_type = 'customer_topup' WHERE reference_id = $1`, top.ID},
		"checkpoint_mismatch": {
			`INSERT INTO account_checkpoints (account_id, through_entry_id, balance_minor_units) SELECT $1, MAX(id), 1 FROM ledger_entries`,
			`DELETE FROM account_checkpoints WHERE account_id = $1`, account},
	} {
		if _, err := s.db.Exec(sql[0], sql[2]); err != nil {
			t.Fatal(err)
		}
		found := violations(t, s, check)
		if _, err := s.db.Exec(sql[1], sql[2]); err != nil {
			t.Fatal(err)
		}
		if len(found) != 1 || found[0] != sql[2] {
			t.Errorf("%s reported %v, want %s", check, found, sql[2])
		}
	}
}

// Rolling the migration back and forward must not forget which transfers
// were credited, or they could be credited again.
func TestTopUpsSurviveMigrationRollback(t *testing.T) {
	s := testStore(t)
	id, ref := approvedCustomer(t, s), "ROLL-"+randomHex(6)
	if _, err := s.TopUpCustomer(id, 700, ref, ""); err != nil {
		t.Fatal(err)
	}
	m, err := newMigrator(s.db)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Migrate(5); err != nil {
		t.Fatal(err)
	}
	if err := m.Up(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TopUpCustomer(id, 700, ref, ""); !errors.Is(err, errDuplicateTopUp) {
		t.Errorf("after a rollback the same transfer gave %v, want a duplicate", err)
	}
	if v := violations(t, s, "credit_without_topup"); len(v) != 0 {
		t.Errorf("credit lost its top-up record: %v", v)
	}
}
