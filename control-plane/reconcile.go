package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/lib/pq"
)

func pqStringArray(v []string) any { return pq.Array(v) }

func splitCSV(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// ReconciliationCheck is one invariant of the money model. Violations is
// the number of offending rows; Sample lists a few of their ids.
type ReconciliationCheck struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Violations  int      `json:"violations"`
	Sample      []string `json:"sample,omitempty"`
}

type ReconciliationReport struct {
	OK     bool                  `json:"ok"`
	Checks []ReconciliationCheck `json:"checks"`
}

// reconciliationQueries each return the ids of rows that break one
// invariant. An empty result everywhere means the ledger, the payout
// records and the sessions agree.
var reconciliationQueries = []struct{ name, description, query string }{
	{"unbalanced_entry_groups", "every ledger entry group must have equal debits and credits",
		`SELECT entry_group_id FROM ledger_entries GROUP BY entry_group_id
		 HAVING SUM(CASE WHEN direction='credit' THEN amount_minor_units ELSE 0 END)
		     <> SUM(CASE WHEN direction='debit'  THEN amount_minor_units ELSE 0 END)`},
	{"payout_without_reservation", "every persisted payout must have exactly its reservation booked",
		`SELECT p.id::text FROM payout_requests p
		 LEFT JOIN ledger_entries l ON l.reference_type='payout' AND l.reference_id=p.id::text
		      AND l.account_id=p.user_id AND l.direction='debit'
		 WHERE l.id IS NULL OR l.amount_minor_units <> p.amount_minor_units`},
	{"failed_payout_not_reversed", "a failed payout must have its funds returned to the user",
		`SELECT p.id::text FROM payout_requests p
		 LEFT JOIN ledger_entries l ON l.reference_type='payout_reversal' AND l.reference_id=p.id::text
		      AND l.account_id=p.user_id AND l.direction='credit'
		 WHERE p.status='failed' AND l.id IS NULL`},
	{"successful_payout_not_settled", "a successful payout must be settled out of payout_clearing",
		`SELECT p.id::text FROM payout_requests p
		 LEFT JOIN ledger_entries l ON l.reference_type='payout_settlement' AND l.reference_id=p.id::text
		      AND l.account_id='payout_settled' AND l.direction='credit'
		 WHERE p.status='success' AND l.id IS NULL`},
	{"payout_both_settled_and_reversed", "no payout may be both paid out and refunded",
		`SELECT a.reference_id FROM ledger_entries a JOIN ledger_entries b
		   ON a.reference_id=b.reference_id AND a.reference_type='payout_settlement' AND b.reference_type='payout_reversal'
		 WHERE a.direction='credit' AND b.direction='credit'`},
	{"session_credited_more_than_once", "a session may produce at most one earning booking",
		`SELECT reference_id FROM ledger_entries WHERE reference_type='bandwidth_earning' AND direction='credit'
		 GROUP BY reference_id HAVING COUNT(*) > 1`},
	{"earning_without_finalized_session", "earnings may only be booked for finalized sessions",
		`SELECT l.reference_id FROM ledger_entries l
		 LEFT JOIN bandwidth_sessions s ON s.session_id::text = l.reference_id
		 WHERE l.reference_type='bandwidth_earning' AND l.direction='credit' AND (s.session_id IS NULL OR s.status <> 'finalized')`},
	{"negative_user_balance", "no user wallet may go below zero",
		`SELECT account_id FROM ledger_entries WHERE account_type='user_wallet' GROUP BY account_id
		 HAVING SUM(CASE WHEN direction='credit' THEN amount_minor_units ELSE -amount_minor_units END) < 0`},
	{"negative_customer_credit", "no customer may go below zero credit",
		`SELECT account_id FROM ledger_entries WHERE account_type='customer_credit' GROUP BY account_id
		 HAVING SUM(CASE WHEN direction='credit' THEN amount_minor_units ELSE -amount_minor_units END) < 0`},
	{"topup_not_credited", "every recorded top-up must be credited to its customer, for the same amount",
		`SELECT t.id::text FROM enterprise_topups t
		 LEFT JOIN ledger_entries l ON l.reference_type='customer_topup' AND l.reference_id=t.id::text
		      AND l.account_id='ent:' || t.enterprise_client_id AND l.direction='credit'
		 WHERE l.id IS NULL OR l.amount_minor_units <> t.amount_minor_units`},
	{"credit_without_topup", "customer credit may only come from a recorded top-up",
		`SELECT l.reference_id FROM ledger_entries l
		 LEFT JOIN enterprise_topups t ON t.id::text = l.reference_id AND l.account_id = 'ent:' || t.enterprise_client_id
		 WHERE l.account_type='customer_credit' AND l.direction='credit'
		   AND (l.reference_type <> 'customer_topup' OR t.id IS NULL)`},
	{"usage_booked_wrongly", "booked usage must have charged the customer and paid the node owner exactly what its row says",
		`SELECT u.id::text FROM usage_hourly u JOIN nodes n ON n.id = u.node_id
		 LEFT JOIN ledger_entries d ON d.reference_type='usage' AND d.reference_id=u.id::text
		      AND d.account_id='ent:' || u.enterprise_client_id AND d.direction='debit'
		 LEFT JOIN ledger_entries c ON c.reference_type='usage' AND c.reference_id=u.id::text
		      AND c.account_id=n.user_id AND c.direction='credit'
		 WHERE CASE WHEN u.booked_at IS NULL THEN d.id IS NOT NULL OR c.id IS NOT NULL
		            ELSE COALESCE(d.amount_minor_units, 0) <> u.charged_minor_units
		              OR COALESCE(c.amount_minor_units, 0) <> u.earned_minor_units END`},
	{"booking_without_usage", "usage bookings must come from a usage row",
		`SELECT DISTINCT l.reference_id FROM ledger_entries l
		 LEFT JOIN usage_hourly u ON u.id::text = l.reference_id
		 WHERE l.reference_type='usage' AND u.id IS NULL`},
	{"metered_bytes_mismatch", "every byte reported for a session must be in usage exactly once",
		`SELECT COALESCE(s.k, u.k) FROM
		   (SELECT enterprise_client_id || '/' || node_id AS k, SUM(gateway_confirmed_bytes) AS bytes
		      FROM bandwidth_sessions WHERE last_report_at IS NOT NULL GROUP BY 1) s
		 FULL JOIN
		   (SELECT enterprise_client_id || '/' || node_id AS k, SUM(bytes) AS bytes FROM usage_hourly GROUP BY 1) u ON u.k = s.k
		 WHERE COALESCE(s.bytes, 0) <> COALESCE(u.bytes, 0)`},
	{"usage_booking_overdue", "finished usage must be booked within three hours; otherwise the worker is not running",
		`SELECT id::text FROM usage_hourly WHERE booked_at IS NULL AND hour < now() - interval '4 hours'
		   AND bytes::numeric * customer_price >= 100::numeric * 1073741824`},
	{"checkpoint_mismatch", "a saved balance must equal the full ledger history up to its entry",
		`SELECT c.account_id FROM account_checkpoints c
		 LEFT JOIN ledger_entries l ON l.account_id = c.account_id AND l.id <= c.through_entry_id
		 GROUP BY c.account_id, c.balance_minor_units
		 HAVING c.balance_minor_units <> COALESCE(SUM(CASE WHEN l.direction='credit' THEN l.amount_minor_units ELSE -l.amount_minor_units END), 0)`},
	{"clearing_mismatch", "payout_clearing must equal the reserved funds of payouts still in flight (legacy reserve-only references included)",
		`SELECT 'payout_clearing' WHERE
		   COALESCE((SELECT SUM(CASE WHEN direction='credit' THEN amount_minor_units ELSE -amount_minor_units END)
		             FROM ledger_entries WHERE account_id='payout_clearing'), 0)
		 <> COALESCE((SELECT SUM(amount_minor_units) FROM payout_requests WHERE status IN ('reserved','submitted','needs_review')), 0)
		  + COALESCE((SELECT SUM(CASE WHEN l.direction='credit' THEN l.amount_minor_units ELSE -l.amount_minor_units END)
		             FROM ledger_entries l
		             WHERE l.account_id='payout_clearing'
		               AND NOT EXISTS (SELECT 1 FROM payout_requests p WHERE p.id::text = l.reference_id)), 0)`},
}

func runReconciliation(db *sql.DB) (*ReconciliationReport, error) {
	report := &ReconciliationReport{OK: true}
	for _, c := range reconciliationQueries {
		rows, err := db.Query(c.query)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", c.name, err)
		}
		check := ReconciliationCheck{Name: c.name, Description: c.description}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			check.Violations++
			if len(check.Sample) < 5 {
				check.Sample = append(check.Sample, id)
			}
		}
		rows.Close()
		if check.Violations > 0 {
			report.OK = false
		}
		report.Checks = append(report.Checks, check)
	}
	return report, nil
}

// runReconcileCommand implements `control-plane reconcile`: prints the
// report as JSON and exits non-zero if any invariant is violated, so it
// can run in CI and as a scheduled job.
func runReconcileCommand() int {
	db, err := sql.Open("postgres", databaseURL())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer db.Close()
	report, err := runReconciliation(db)
	if err != nil {
		fmt.Fprintln(os.Stderr, "reconcile:", err)
		return 1
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.Encode(report)
	if !report.OK {
		return 1
	}
	return 0
}
