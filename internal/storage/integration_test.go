package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/orivstelq/payment-reconciliation-workbench/internal/audit"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/domain"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/ingestion"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/money"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/reconciliation"
)

func openTest(t testing.TB) *Store {
	t.Helper()
	source := os.Getenv("WORKBENCH_TEST_DATABASE")
	if source == "" {
		t.Skip("WORKBENCH_TEST_DATABASE is required for PostgreSQL integration")
	}
	ctx := context.Background()
	owner, err := Open(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("workbench_test_%d_%d", os.Getpid(), time.Now().UnixNano())
	if _, err := owner.DB.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		owner.DB.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, err := owner.DB.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		if err != nil {
			t.Error(err)
		}
		owner.DB.Close()
	})
	uri, err := url.Parse(source)
	if err != nil {
		t.Fatal(err)
	}
	q := uri.Query()
	q.Set("search_path", schema)
	uri.RawQuery = q.Encode()
	s, err := Open(ctx, uri.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.DB.Close)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	return s
}

func executeSQL(t testing.TB, s *Store, query string, args ...any) {
	t.Helper()
	if _, err := s.DB.Exec(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func createFixture(t testing.TB, s *Store) (domain.Relationship, int64, int64) {
	t.Helper()
	ctx := t.Context()
	executeSQL(t, s, `INSERT INTO organization VALUES(1,'Integration');
  INSERT INTO app_user(username,password_hash,role) VALUES('operator','unused-test-hash','operator'),('checker','unused-test-hash','approver');
  INSERT INTO entity(label) VALUES('Entity'); INSERT INTO account(entity_id,kind,label) VALUES(1,'processor','Processor'),(1,'bank','Bank');
  INSERT INTO relationship(entity_id,label,kind,currency,left_id,right_id) VALUES(1,'Settlement','payout_bank','USD',1,2);
  INSERT INTO rule(relationship_id,window_days,max_pool,max_subset,budget) VALUES(1,5,60,8,40000)`)
	var left, right int64
	err := s.Write(ctx, func(tx pgx.Tx) error {
		seq, err := Append(ctx, tx, 1, "fixture.import", map[string]any{})
		if err != nil {
			return err
		}
		for i := 1; i <= 2; i++ {
			var id int64
			cat := []string{"payout_initiated", "bank_credit"}[i-1]
			target := []*int64{&left, &right}[i-1]
			digest := fmt.Sprintf("%064x", i)
			err := tx.QueryRow(ctx, `INSERT INTO import_batch(account_id,user_id,format,digest,audit_seq,result)
    VALUES($1,1,'fixture',$2,$3,'{}') RETURNING id`, i, digest, seq).Scan(&id)
			if err != nil {
				return err
			}
			row := domain.Evidence{Format: "fixture", Row: 1, AccountID: int64(i), Category: cat, Net: 100, Gross: 100, Currency: "USD", Reference: "ref_a", Effective: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)}
			if i == 1 {
				row.Payout = "po_fixture"
			}
			err = tx.QueryRow(ctx, `INSERT INTO evidence(account_id,import_id,audit_seq,row_number,source_namespace,source_id,reference,related,payout,currency,category,effective,gross,net,quarantined,fingerprint,body)
    VALUES($1,$2,$3,1,'fixture','fixture_a','ref_a','',$8,'USD',$4,$5,100,100,false,$6,$7) RETURNING id`, i, id, seq, cat, row.Effective, digest, row, row.Payout).Scan(target)
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	rel, _, err := Resolve(ctx, s.DB, RunInput{RelationshipID: 1})
	if err != nil {
		t.Fatal(err)
	}
	return rel, left, right
}

func TestPostgresConcurrentAllocationAndImmutableEvidence(t *testing.T) {
	s := openTest(t)
	rel, left, right := createFixture(t, s)
	ctx := t.Context()
	write := func(units int64) error {
		return s.Write(ctx, func(tx pgx.Tx) error {
			seq, err := Append(ctx, tx, 1, "match.test", map[string]any{})
			if err != nil {
				return err
			}
			_, err = commitMatch(ctx, tx, rel.ID, 0, seq, domain.Match{Legs: []domain.Leg{{EvidenceID: left, Side: "left", Units: units}, {EvidenceID: right, Side: "right", Units: units}}})
			return err
		})
	}
	var group sync.WaitGroup
	outcome := make(chan error, 2)
	for i := 0; i < 2; i++ {
		group.Go(func() { outcome <- write(70) })
	}
	group.Wait()
	close(outcome)
	successes := 0
	for err := range outcome {
		if err == nil {
			successes++
			continue
		}
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
			t.Fatal(err)
		}
	}
	if successes != 1 {
		t.Fatal(successes)
	}
	if err := write(30); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `UPDATE evidence SET net=200 WHERE id=$1`, left); err == nil {
		t.Fatal("immutable evidence updated")
	}
	head, err := Head(ctx, s.DB)
	if err != nil {
		t.Fatal(err)
	}
	events, err := Events(ctx, s.DB, head.Sequence)
	if err != nil {
		t.Fatal(err)
	}
	if err := audit.Verify(events, head); err != nil {
		t.Fatal(err)
	}
	if len(events) != 3 {
		t.Fatal("failed allocation persisted an audit record")
	}
}

func TestPostgresStaleLeaseCannotCommit(t *testing.T) {
	s := openTest(t)
	rel, left, right := createFixture(t, s)
	ctx := t.Context()
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	input := RunInput{RelationshipID: rel.ID, From: from, To: from.AddDate(0, 0, 20)}
	err := s.Write(ctx, func(tx pgx.Tx) error { _, err := Queue(ctx, tx, 1, input); return err })
	if err != nil {
		t.Fatal(err)
	}
	first, err := s.Claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	executeSQL(t, s, `UPDATE job SET lease_until=clock_timestamp()-interval '1 second' WHERE id=$1`, first.ID)
	second, err := s.Claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != second.ID || first.Attempt+1 != second.Attempt {
		t.Fatal(first, second)
	}
	matches := reconciliation.Result{Matches: []domain.Match{{Legs: []domain.Leg{{EvidenceID: left, Side: "left", Units: 100}, {EvidenceID: right, Side: "right", Units: 100}}}}}
	if err := s.CommitJob(ctx, first, rel, matches); !errors.Is(err, domain.ErrLease) {
		t.Fatal(err)
	}
	if err := s.CommitJob(ctx, second, rel, matches); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM match_group`).Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
}

func TestPostgresHeartbeatAndFinalFenceDuringCommit(t *testing.T) {
	for _, expire := range []bool{false, true} {
		name := "renewed lease commits"
		if expire {
			name = "expired lease rolls back"
		}
		t.Run(name, func(t *testing.T) {
			s := openTest(t)
			rel, left, right := createFixture(t, s)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			if err := s.Write(ctx, func(tx pgx.Tx) error {
				_, err := Queue(ctx, tx, 1, RunInput{RelationshipID: rel.ID, From: from, To: from.AddDate(0, 0, 8)})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			job, err := s.Claim(ctx)
			if err != nil {
				t.Fatal(err)
			}
			// Pause after the match-group foreign key has checked the referenced job.
			executeSQL(t, s, `CREATE FUNCTION wait_for_test_allocation() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN PERFORM pg_advisory_xact_lock(842676,71); RETURN NEW; END $$;
 CREATE TRIGGER wait_for_test_allocation BEFORE INSERT ON allocation FOR EACH ROW EXECUTE FUNCTION wait_for_test_allocation()`)
			barrier, err := s.DB.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer barrier.Release()
			if _, err := barrier.Exec(ctx, `SELECT pg_advisory_lock(842676,71)`); err != nil {
				t.Fatal(err)
			}
			defer barrier.Exec(context.Background(), `SELECT pg_advisory_unlock(842676,71)`)
			done := make(chan error, 1)
			go func() {
				done <- s.CommitJob(ctx, job, rel, reconciliation.Result{Matches: []domain.Match{{Legs: []domain.Leg{
					{EvidenceID: left, Side: "left", Units: 100}, {EvidenceID: right, Side: "right", Units: 100},
				}}}})
			}()
			for {
				var waiting bool
				if err := s.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='advisory'
 AND classid=842676 AND objid=71 AND objsubid=2 AND NOT granted)`).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
				if waiting {
					break
				}
				select {
				case err := <-done:
					t.Fatalf("commit finished before the barrier: %v", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-time.After(5 * time.Millisecond):
				}
			}
			heartbeat, stop := context.WithTimeout(ctx, 2*time.Second)
			if !s.renew(heartbeat, job, 50) {
				stop()
				t.Fatal("heartbeat could not renew while the financial transaction was writing allocations")
			}
			stop()
			if expire {
				executeSQL(t, s, `UPDATE job SET lease_until=clock_timestamp()-interval '1 second' WHERE id=$1`, job.ID)
			}
			if _, err := barrier.Exec(ctx, `SELECT pg_advisory_unlock(842676,71)`); err != nil {
				t.Fatal(err)
			}
			if err := <-done; (!expire && err != nil) || (expire && !errors.Is(err, domain.ErrLease)) {
				t.Fatal(err)
			}
			var matches, audited int
			if err := s.DB.QueryRow(ctx, `SELECT (SELECT count(*) FROM match_group WHERE job_id=$1),
 (SELECT count(*) FROM audit_event WHERE action='run.completed')`, job.ID).Scan(&matches, &audited); err != nil {
				t.Fatal(err)
			}
			if (expire && (matches != 0 || audited != 0)) || (!expire && (matches != 1 || audited != 1)) {
				t.Fatal(matches, audited)
			}
		})
	}
}

func TestPostgresPayoutFailureOutsideRunWindow(t *testing.T) {
	s := openTest(t)
	rel, left, _ := createFixture(t, s)
	ctx := t.Context()
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	input := RunInput{RelationshipID: rel.ID, From: from, To: from.AddDate(0, 0, 10)}
	run := func() Job {
		t.Helper()
		if err := s.Write(ctx, func(tx pgx.Tx) error { _, err := Queue(ctx, tx, 1, input); return err }); err != nil {
			t.Fatal(err)
		}
		job, err := s.Claim(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.execute(ctx, job); err != nil {
			t.Fatal(err)
		}
		return job
	}
	first := run()
	var period int64
	if err := s.Write(ctx, func(tx pgx.Tx) error {
		var err error
		period, err = NewPeriod(ctx, tx, 1, input)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		state, _, err := CheckPeriod(ctx, s.DB, period)
		if err != nil || strings.Join(state.Blockers, "; ") != want {
			t.Fatalf("blockers %v, error %v, want %q", state.Blockers, err, want)
		}
	}
	check("")
	var items []domain.Evidence
	report, err := ingestion.Parse(strings.NewReader("balance_transaction_id,source_id,reporting_category,currency,gross,fee,net,created_utc\n"+
		"txn_failure,po_fixture,payout_failure,USD,1.00,0.00,1.00,2026-02-15\n"), ingestion.Profile{Format: "stripe_balance"}, 25,
		func(item domain.Evidence) error { items = append(items, item); return nil })
	if err != nil || report.Accepted != 1 {
		t.Fatal(report, err)
	}
	if err := s.Stage(ctx, "failure", 1, 1, "stripe_balance", report, items); err != nil {
		t.Fatal(err)
	}
	if err := s.Write(ctx, func(tx pgx.Tx) error { _, err := Confirm(ctx, tx, 1, "failure"); return err }); err != nil {
		t.Fatal(err)
	}
	check("A completed reconciliation run must cover current evidence for the period")
	historical := input
	historical.Cutoff = first.Cutoff
	replay, err := s.Simulate(ctx, historical)
	if err != nil || len(replay.Matches) != 1 || len(replay.Findings) != 0 {
		t.Fatal(replay, err)
	}
	second := run()
	check("1 relationship exceptions remain open")
	var kind string
	var evidence int64
	var trace domain.Trace
	err = s.DB.QueryRow(ctx, `SELECT kind,evidence_id,detail FROM run_finding WHERE job_id=$1`, second.ID).Scan(&kind, &evidence, &trace)
	if err != nil || kind != "payout_failed" || evidence != left || len(trace.ControlIDs) != 1 {
		t.Fatal(kind, evidence, trace, err)
	}
}

func TestPostgresLedgerMatchesActivityFromFailedPayout(t *testing.T) {
	s := openTest(t)
	bankRel, _, _ := createFixture(t, s)
	ctx := t.Context()
	var ledgerID, relID int64
	if err := s.Write(ctx, func(tx pgx.Tx) error {
		var err error
		ledgerID, err = Configure(ctx, tx, 1, "accounts", Configuration{Label: "Ledger", Kind: "ledger", EntityID: 1, SourceRef: "clearing"})
		if err != nil {
			return err
		}
		relID, err = Configure(ctx, tx, 1, "relationships", Configuration{Label: "Ledger to processor", Kind: domain.LedgerActivity,
			EntityID: 1, Currency: "USD", LeftID: ledgerID, RightID: bankRel.LeftID})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []struct {
		account     int64
		format, csv string
	}{
		{bankRel.LeftID, "stripe_itemized", "balance_transaction_id,source_id,reporting_category,currency,gross,fee,net,created_utc,automatic_payout_id\n" +
			"txn_charge,ch_fixture,charge,USD,1.00,0.00,1.00,2026-01-02,po_fixture\n" +
			"txn_failure,po_fixture,payout_failure,USD,1.00,0.00,1.00,2026-01-03,po_fixture\n"},
		{ledgerID, "ledger_csv", "journal_id,posting_id,account,timestamp,external_reference,amount,currency,side\n" +
			"journal1,debit1,clearing,2026-01-02,ch_fixture,1.00,USD,debit\n" +
			"journal1,credit1,sales,2026-01-02,ch_fixture,1.00,USD,credit\n"},
	} {
		var items []domain.Evidence
		report, err := ingestion.Parse(strings.NewReader(fixture.csv), ingestion.Profile{Format: fixture.format}, 10,
			func(item domain.Evidence) error { items = append(items, item); return nil })
		if err != nil || report.Accepted != 2 {
			t.Fatal(report, err)
		}
		if err := s.Stage(ctx, fixture.format, 1, fixture.account, fixture.format, report, items); err != nil {
			t.Fatal(err)
		}
		if err := s.Write(ctx, func(tx pgx.Tx) error { _, err := Confirm(ctx, tx, 1, fixture.format); return err }); err != nil {
			t.Fatal(err)
		}
	}
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := s.Write(ctx, func(tx pgx.Tx) error {
		_, err := Queue(ctx, tx, 1, RunInput{RelationshipID: relID, From: from, To: from.AddDate(0, 0, 8)})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	job, err := s.Claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.execute(ctx, job); err != nil {
		t.Fatal(err)
	}
	var matched, failed int
	err = s.DB.QueryRow(ctx, `SELECT (SELECT count(*) FROM match_group WHERE job_id=$1),
 (SELECT count(*) FROM run_finding WHERE job_id=$1 AND kind='payout_failed')`, job.ID).Scan(&matched, &failed)
	if err != nil || matched != 1 || failed != 0 {
		t.Fatal(matched, failed, err)
	}
}

func TestPostgresCloseRequiresReviewOfUnallocatedEvidence(t *testing.T) {
	s := openTest(t)
	rel, left, right := createFixture(t, s)
	ctx := t.Context()
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	input := RunInput{RelationshipID: rel.ID, From: from, To: from.AddDate(0, 0, 10)}
	var period int64
	if err := s.Write(ctx, func(tx pgx.Tx) error {
		var err error
		period, err = NewPeriod(ctx, tx, 1, input)
		if err != nil {
			return err
		}
		_, err = Queue(ctx, tx, 1, input)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	job, err := s.Claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Model a covering run with a partial match and a missing or already closed finding.
	if err := s.CommitJob(ctx, job, rel, reconciliation.Result{Matches: []domain.Match{{Legs: []domain.Leg{
		{EvidenceID: left, Side: "left", Units: 50}, {EvidenceID: right, Side: "right", Units: 50},
	}}}}); err != nil {
		t.Fatal(err)
	}
	check := func(want int) {
		t.Helper()
		state, _, err := CheckPeriod(ctx, s.DB, period)
		var expected []string
		if want != 0 {
			expected = []string{fmt.Sprintf("%d evidence records have unreviewed unallocated amounts", want)}
		}
		if err != nil || !slices.Equal(state.Blockers, expected) {
			t.Fatalf("blockers %v, error %v, unreviewed want %d", state.Blockers, err, want)
		}
	}
	review := func(key string, evidenceID int64, currency, amount string, allowed bool) int64 {
		t.Helper()
		var entry int64
		if err := s.Write(ctx, func(tx pgx.Tx) error {
			var exceptionID int64
			if err := tx.QueryRow(ctx, `INSERT INTO exception(scope_key,relationship_id,evidence_id,kind,severity,detail)
 VALUES($1,$2,$3,'candidate_pool_exceeded','warning','{}') RETURNING id`, key, rel.ID, evidenceID).Scan(&exceptionID); err != nil {
				return err
			}
			proposal, err := Propose(ctx, tx, 1, ProposalInput{Kind: "journal", ExceptionID: exceptionID,
				Currency: currency, Amount: amount, Debit: "variance", Credit: "cash", Rationale: "Review the fixture variance"})
			if err != nil {
				return err
			}
			if err := Decide(ctx, tx, 2, proposal, Decision{Approve: true, Rationale: "Checked fixture evidence"}); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `SELECT id FROM journal WHERE proposal_id=$1`, proposal).Scan(&entry)
		}); err != nil {
			if allowed || !(errors.Is(err, domain.ErrConflict) || errors.Is(err, domain.ErrInvalid)) {
				t.Fatal(err)
			}
		} else if !allowed {
			t.Fatal("out-of-scope journal posted")
		}
		return entry
	}
	check(2)
	review("wrong currency", left, "EUR", "0.50", false)
	review("wrong amount", right, "USD", "0.49", false)
	check(2)
	leftEntry := review("left review", left, "USD", "0.50", true)
	check(1)
	rightEntry := review("right review", right, "USD", "0.50", true)
	check(0)
	if err := s.Write(ctx, func(tx pgx.Tx) error {
		if _, err := PreparePeriod(ctx, tx, 1, period); err != nil {
			return err
		}
		_, err := ClosePeriod(ctx, tx, 2, period)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var rows []struct {
		ID    int64  `json:"evidence_id"`
		Units string `json:"units"`
		Entry int64  `json:"review_entry_id"`
	}
	if err := s.DB.QueryRow(ctx, `SELECT body->'unallocated_evidence' FROM close_snapshot WHERE period_id=$1`, period).Scan(&rows); err != nil ||
		len(rows) != 2 || rows[0].ID != left || rows[0].Units != "50" || rows[0].Entry != leftEntry ||
		rows[1].ID != right || rows[1].Units != "50" || rows[1].Entry != rightEntry {
		t.Fatal(rows, err)
	}
}

func TestPostgresStatementBalanceMismatchNeedsReview(t *testing.T) {
	s := openTest(t)
	rel, _, _ := createFixture(t, s)
	ctx := t.Context()
	row := domain.Evidence{Category: "bank_credit", Currency: "USD", Format: "camt053", Row: 1, Net: 200, Gross: 200,
		SourceID: "statement_credit", Effective: time.Date(2026, 1, 4, 0, 0, 0, 0, time.UTC)}
	check := ingestion.StatementBalance{Statement: 1, Status: "mismatch", Currency: "USD", Opening: "1000", Movement: "200", Closing: "1199", Difference: "-1"}
	report := ingestion.Result{Digest: fmt.Sprintf("%064x", 10), Rows: 1, Accepted: 1, BalanceChecks: []ingestion.StatementBalance{check}}
	if err := s.Stage(ctx, "statement", 1, rel.RightID, "camt053", report, []domain.Evidence{row}); err != nil {
		t.Fatal(err)
	}
	if err := s.Write(ctx, func(tx pgx.Tx) error { _, err := Confirm(ctx, tx, 1, "statement"); return err }); err != nil {
		t.Fatal(err)
	}
	var detail ingestion.StatementBalance
	err := s.DB.QueryRow(ctx, `SELECT detail FROM exception WHERE kind='statement_balance_mismatch' AND status='open'`).Scan(&detail)
	if err != nil || detail != check {
		t.Fatal(detail, err)
	}
}

func TestPostgresRefundAndDisputeFeeVersions(t *testing.T) {
	s := openTest(t)
	_, _, _ = createFixture(t, s)
	ctx := t.Context()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	add := func(category string, effective time.Time, fixed int64, credit bool) int64 {
		t.Helper()
		var id int64
		if err := s.Write(ctx, func(tx pgx.Tx) error {
			var err error
			id, err = Configure(ctx, tx, 1, "fee-schedules", Configuration{AccountID: 1, Currency: "USD", Category: category,
				Effective: effective, Fee: &money.Fee{Denominator: 1, Fixed: fixed, Rounding: "half_even", Credit: credit}})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	add("refund_issued", start, 75, true)
	disputeSchedule := add("dispute_fee", start, 1500, false)
	first, err := Head(ctx, s.DB)
	if err != nil {
		t.Fatal(err)
	}
	refundSchedule := add("refund_issued", start.AddDate(0, 0, 1), 50, true)
	latest, err := Head(ctx, s.DB)
	if err != nil {
		t.Fatal(err)
	}
	at := start.AddDate(0, 0, 2)
	items := []reconciliation.Item{
		{Evidence: domain.Evidence{ID: 1, AccountID: 1, Category: "refund_issued", SourceCategory: "refund", Gross: -2500, Fee: -75, Effective: at}},
		{Evidence: domain.Evidence{ID: 2, AccountID: 1, Category: "dispute_fee", Net: -1750, Effective: at}},
		{Evidence: domain.Evidence{ID: 3, AccountID: 1, Category: "refund_issued", SourceCategory: "partial_capture_reversal", Gross: -500, Fee: 0, Effective: at}},
	}
	relation := domain.Relationship{Kind: domain.LedgerActivity, RightID: 1, Currency: "USD"}
	input := RunInput{From: start, To: start.AddDate(0, 1, 0), Cutoff: first.Sequence}
	prior, err := s.feeFindings(ctx, items, input, relation, 1)
	if err != nil || len(prior) != 1 || prior[0].EvidenceID != 2 || prior[0].Kind != "fee_variance" ||
		prior[0].Trace.LeftAmount != "1750" || prior[0].Trace.RightAmount != "1500" || prior[0].Trace.FeeScheduleID != disputeSchedule {
		t.Fatal(prior, err)
	}
	input.Cutoff = latest.Sequence
	current, err := s.feeFindings(ctx, items, input, relation, 1)
	if err != nil || len(current) != 2 || current[0].EvidenceID != 1 || current[0].Trace.LeftAmount != "-75" ||
		current[0].Trace.RightAmount != "-50" || current[0].Trace.FeeScheduleID != refundSchedule {
		t.Fatal(current, err)
	}
}

func TestPostgresBusinessDayRuleLoadsCandidateBeyondCalendarWindow(t *testing.T) {
	s := openTest(t)
	relation, _, _ := createFixture(t, s)
	ctx := t.Context()
	friday := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	row := domain.Evidence{Category: "bank_credit", Currency: "USD", Format: "bank_csv", Row: 1, Net: 300, Gross: 300,
		SourceID: "tuesday_credit", Effective: friday.AddDate(0, 0, 4)}
	report := ingestion.Result{Digest: fmt.Sprintf("%064x", 15), Rows: 1, Accepted: 1}
	if err := s.Stage(ctx, "weekend", 1, relation.RightID, "bank_csv", report, []domain.Evidence{row}); err != nil {
		t.Fatal(err)
	}
	var ruleID int64
	if err := s.Write(ctx, func(tx pgx.Tx) error {
		if _, err := Confirm(ctx, tx, 1, "weekend"); err != nil {
			return err
		}
		var err error
		ruleID, err = Configure(ctx, tx, 1, "rules", Configuration{RelationshipID: relation.ID,
			Rule: &domain.Rule{WindowDays: 1, MaxPool: 60, MaxSubset: 8, Budget: 40000, BusinessDays: true, Holidays: []string{"2026-01-05"}}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	head, err := Head(ctx, s.DB)
	if err != nil {
		t.Fatal(err)
	}
	input := RunInput{RelationshipID: relation.ID, RuleID: ruleID, From: friday, To: friday.AddDate(0, 0, 1), Cutoff: head.Sequence}
	rel, rule, err := Resolve(ctx, s.DB, input)
	if err != nil || !rule.BusinessDays || len(rule.Holidays) != 1 || rule.Holidays[0] != "2026-01-05" {
		t.Fatal(rule, err)
	}
	businessRows, err := snapshot(ctx, s.DB, input, rel, rule)
	if err != nil || len(businessRows) != 3 || businessRows[2].Evidence.SourceID != row.SourceID {
		t.Fatal(businessRows, err)
	}
	rule.BusinessDays, rule.Holidays = false, nil
	calendarRows, err := snapshot(ctx, s.DB, input, rel, rule)
	if err != nil || len(calendarRows) != 2 {
		t.Fatal(calendarRows, err)
	}
}

func TestPostgresImportIdentityAndApproval(t *testing.T) {
	s := openTest(t)
	_, _, _ = createFixture(t, s)
	ctx := t.Context()
	importOne := func(token, data string) ImportResult {
		t.Helper()
		var items []domain.Evidence
		report, err := ingestion.Parse(strings.NewReader(data), ingestion.Profile{Format: "bank_csv"}, 100, func(e domain.Evidence) error { items = append(items, e); return nil })
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Stage(ctx, token, 1, 2, "bank_csv", report, items); err != nil {
			t.Fatal(err)
		}
		var result ImportResult
		err = s.Write(ctx, func(tx pgx.Tx) error {
			out, err := Confirm(ctx, tx, 1, token)
			result = out
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	header := "posting_date,currency,amount,transaction_id\n"
	first := importOne("first", header+"2026-01-03,USD,1.00,deposit\n2026-01-03,USD,1.00,\n2026-01-03,USD,1.00,\n")
	if first.Accepted != 3 {
		t.Fatal(first)
	}
	duplicate := importOne("duplicate", header+"2026-01-03,USD,1.00,deposit\n2026-01-03,USD,1.00,\n2026-01-03,USD,1.00,\n")
	if !duplicate.Duplicate || duplicate.ID != first.ID {
		t.Fatal(duplicate)
	}
	conflict := importOne("conflict", header+"2026-01-03,USD,2.00,deposit\n")
	if conflict.Conflicts != 1 || conflict.Quarantined != 1 {
		t.Fatal(conflict)
	}
	var exception, proposal int64
	if err := s.DB.QueryRow(ctx, `SELECT id FROM exception WHERE kind='conflicting_source_record'`).Scan(&exception); err != nil {
		t.Fatal(err)
	}
	err := s.Write(ctx, func(tx pgx.Tx) error {
		var err error
		proposal, err = Propose(ctx, tx, 1, ProposalInput{Kind: "journal", ExceptionID: exception, Currency: "USD", Debit: "variance", Credit: "reserve", Amount: "2.00", Rationale: "Synthetic exception adjustment"})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	approve := func(who int64) error {
		return s.Write(ctx, func(tx pgx.Tx) error {
			return Decide(ctx, tx, who, proposal, Decision{Approve: true, Rationale: "Independent review completed"})
		})
	}
	if err := approve(1); !errors.Is(err, domain.ErrForbidden) {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	outcome := make(chan error, 2)
	for i := 0; i < 2; i++ {
		group.Go(func() { outcome <- approve(2) })
	}
	group.Wait()
	close(outcome)
	success := 0
	for err := range outcome {
		if err == nil {
			success++
		} else if !errors.Is(err, domain.ErrConflict) {
			t.Fatal(err)
		}
	}
	if success != 1 {
		t.Fatal(success)
	}
	var raw json.RawMessage
	err = s.DB.QueryRow(ctx, `SELECT to_jsonb(j) FROM journal j`).Scan(&raw)
	if err != nil || !strings.Contains(string(raw), `"units": 200`) {
		t.Fatal(string(raw), err)
	}
}

func TestPostgresConservationAcrossConfiguredPairs(t *testing.T) {
	s := openTest(t)
	rel, left, right := createFixture(t, s)
	ctx := t.Context()
	executeSQL(t, s, `INSERT INTO account(entity_id,kind,label) VALUES(1,'bank','Second bank');
  INSERT INTO relationship(entity_id,label,kind,currency,left_id,right_id) VALUES(1,'Second settlement','payout_bank','USD',1,3)`)
	var alternate int64
	err := s.Write(ctx, func(tx pgx.Tx) error {
		seq, err := Append(ctx, tx, 1, "fixture.second_bank", map[string]any{})
		if err != nil {
			return err
		}
		var batch int64
		if err := tx.QueryRow(ctx, `INSERT INTO import_batch(account_id,user_id,format,digest,audit_seq,result)
   VALUES(3,1,'fixture',repeat('a',64),$1,'{}') RETURNING id`, seq).Scan(&batch); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO evidence(account_id,import_id,audit_seq,row_number,source_namespace,source_id,reference,related,payout,currency,category,effective,gross,net,quarantined,fingerprint,body)
   VALUES(3,$1,$2,1,'fixture','other_deposit','ref_a','','','USD','bank_credit','2026-01-03',100,100,false,repeat('b',64),'{}') RETURNING id`, batch, seq).Scan(&alternate)
	})
	if err != nil {
		t.Fatal(err)
	}
	allocate := func(relation, right, units int64) error {
		return s.Write(ctx, func(tx pgx.Tx) error {
			seq, err := Append(ctx, tx, 1, "fixture.allocation", map[string]any{})
			if err != nil {
				return err
			}
			_, err = commitMatch(ctx, tx, relation, 0, seq, domain.Match{Legs: []domain.Leg{{EvidenceID: left, Side: "left", Units: units}, {EvidenceID: right, Side: "right", Units: units}}})
			return err
		})
	}
	if err := allocate(rel.ID, right, 70); err != nil {
		t.Fatal(err)
	}
	if err := allocate(rel.ID+1, alternate, 100); err == nil {
		t.Fatal("the same payout was allocated above capacity across configured bank pairs")
	}
	if err := allocate(rel.ID+1, alternate, 30); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO allocation VALUES(1,1,$1,'right',1)`, alternate); err == nil {
		t.Fatal("historical match accepted a new allocation leg")
	}
}

func BenchmarkConfirmPostgres10k(b *testing.B) {
	s := openTest(b)
	_, _, _ = createFixture(b, s)
	ctx := b.Context()
	const size = 10000
	at := time.Date(2026, 1, 4, 0, 0, 0, 0, time.UTC)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		items := make([]domain.Evidence, size)
		for j := range items {
			items[j] = domain.Evidence{Row: j + 1, Format: "bank_csv", SourceID: fmt.Sprintf("benchmark_%d_%d", i, j),
				Category: "bank_credit", SourceCategory: "bank_credit", Currency: "USD", Net: 1200, Gross: 1200, Effective: at}
		}
		token := fmt.Sprintf("benchmark_%d", i)
		report := ingestion.Result{Digest: fmt.Sprintf("%064x", i+100), Rows: size, Accepted: size}
		if err := s.Stage(ctx, token, 1, 2, "bank_csv", report, items); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
		err := s.Write(ctx, func(tx pgx.Tx) error {
			result, err := Confirm(ctx, tx, 1, token)
			if err != nil {
				return err
			}
			if result.Accepted != size {
				return fmt.Errorf("expected %d rows, confirmed %d", size, result.Accepted)
			}
			return nil
		})
		if err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(size*b.N)/b.Elapsed().Seconds(), "rows/s")
}
