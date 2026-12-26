package main

import (
	"context"
	"log"
	"time"
)

// sessionReportTimeout is how long a session may go without a report before
// it is taken for abandoned, for example by a gateway that crashed.
const sessionReportTimeout = 10 * time.Minute

// runWorker does the background jobs until ctx ends: booking finished usage,
// closing abandoned sessions, fraud scoring and tidying up. Two control
// planes may run it at once; every step is safe to repeat.
func (s *Store) runWorker(ctx context.Context) {
	t := time.NewTicker(min(time.Minute, usageBookingPeriod))
	defer t.Stop()
	for {
		s.workerPass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Store) workerPass(ctx context.Context) {
	// Money first, and separate: a problem in one job must not stop another.
	if n, err := s.bookFinishedUsage(); err != nil {
		log.Printf("usage booking failed: %v", err)
	} else if n > 0 {
		log.Printf("booked %d usage rows", n)
	}
	if n, err := s.closeAbandonedSessions(); err != nil {
		log.Printf("closing abandoned sessions failed: %v", err)
	} else if n > 0 {
		log.Printf("closed %d abandoned sessions", n)
	}
	if _, err := s.db.Exec(`DELETE FROM credit_leases WHERE expires_at < now() - interval '1 day'`); err != nil {
		log.Printf("removing old leases failed: %v", err)
	}
	if err := s.scoreFinishedSessions(ctx); err != nil {
		log.Printf("fraud scoring failed: %v", err)
	}
}

// closeAbandonedSessions keeps the bytes already reported. If the gateway
// was only cut off, its later totals are still accepted.
func (s *Store) closeAbandonedSessions() (int64, error) {
	res, err := s.db.Exec(
		`UPDATE bandwidth_sessions SET status = 'finalized', ended_at = now()
		  WHERE status = 'active' AND COALESCE(last_report_at, claimed_at, started_at) < now() - make_interval(secs => $1)`,
		sessionReportTimeout.Seconds())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

const (
	scoreBatch         = 500
	maxScoringFailures = 3
)

// scoreFinishedSessions scores sessions that ended in the last day. Scoring
// is fail-open: it never touches money, and while the model is unavailable
// sessions simply stay unscored, which the admin console shows.
func (s *Store) scoreFinishedSessions(ctx context.Context) error {
	rows, err := s.db.Query(
		`SELECT session_id, node_id, gateway_confirmed_bytes, COALESCE(client_reported_bytes, gateway_confirmed_bytes)
		   FROM bandwidth_sessions
		  WHERE status = 'finalized' AND ml_fraud_score IS NULL AND ended_at > now() - interval '1 day'
		  ORDER BY ended_at LIMIT $1`, scoreBatch)
	if err != nil {
		return err
	}
	type job struct {
		sessionID, nodeID string
		gateway, client   uint64
	}
	var jobs []job
	for rows.Next() {
		var j job
		if err := rows.Scan(&j.sessionID, &j.nodeID, &j.gateway, &j.client); err != nil {
			rows.Close()
			return err
		}
		jobs = append(jobs, j)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	failures := 0
	for _, j := range jobs {
		if ctx.Err() != nil {
			return nil
		}
		score, flagged, ok := scoreSessionForFraud(j.sessionID, j.nodeID, j.gateway, j.client, s)
		if !ok {
			if failures++; failures == maxScoringFailures {
				log.Printf("fraud scoring unavailable: %d sessions left unscored for now", len(jobs))
				return nil
			}
			continue
		}
		failures = 0
		if err := s.saveFraudScore(j.sessionID, j.nodeID, score, flagged); err != nil {
			return err
		}
	}
	return nil
}

// saveFraudScore lowers the node's trust score once per flagged session,
// even if two workers scored it. No automatic ban on one flag.
func (s *Store) saveFraudScore(sessionID, nodeID string, score float64, flagged bool) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(
		`UPDATE bandwidth_sessions SET ml_fraud_score = $2, ml_fraud_flag = $3 WHERE session_id = $1 AND ml_fraud_score IS NULL`,
		sessionID, score, flagged)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 1 && flagged {
		if _, err := tx.Exec(`UPDATE nodes SET trust_score = GREATEST(0, trust_score - 15) WHERE id = $1`, nodeID); err != nil {
			return err
		}
	}
	return tx.Commit()
}
