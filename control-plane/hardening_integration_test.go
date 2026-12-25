package main

import (
	"database/sql"
	"os"
	"sync"
	"testing"
	"time"
)

// A finalize must never need a second connection while it holds one: with
// as many overlapping finalizes as the pool has connections, each would
// wait for another for ever and the whole control plane would hang.
func TestOverlappingFinalizesDoNotExhaustThePool(t *testing.T) {
	setup := testStore(t)
	_, nodeID := fundedUser(t, setup, 0)
	const sessions = 40
	ids := make([]string, sessions)
	for i := range ids {
		ids[i] = newApprovedSession(t, setup, nodeID)
	}

	db, err := sql.Open("postgres", os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(4)
	s := &Store{db: db}

	var wg sync.WaitGroup
	errs := make(chan error, sessions)
	for _, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.FinalizeSession(id, bytesPerGiB, bytesPerGiB)
			errs <- err
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("finalizes are deadlocked on the connection pool")
	}
	defer db.Close()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("finalize: %v", err)
		}
	}
}

func TestListPayoutsPagesOldestFirst(t *testing.T) {
	s := testStore(t)
	userID, _ := fundedUser(t, s, 1)
	var want []string
	for i := 0; i < 5; i++ {
		p, _, err := s.CreatePayout(CreatePayoutInput{UserID: userID, IdempotencyKey: "page-" + randomHex(6), Rail: "vtu", Amount: 100})
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, p.ID)
	}
	// Rows that share a timestamp must be neither skipped nor repeated.
	if _, err := s.db.Exec(`UPDATE payout_requests SET created_at = now() WHERE id = ANY($1::uuid[])`, pqStringArray(want[1:4])); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	after := ""
	for page := 0; page < 10; page++ {
		list, err := s.ListPayoutsAfter(userID, []string{"reserved"}, after, 2)
		if err != nil {
			t.Fatal(err)
		}
		if len(list) == 0 {
			break
		}
		for _, p := range list {
			if seen[p.ID] {
				t.Fatalf("payout %s returned twice", p.ID)
			}
			seen[p.ID] = true
			after = p.ID
		}
	}
	if len(seen) != len(want) {
		t.Fatalf("paged through %d payouts, want %d", len(seen), len(want))
	}
}
