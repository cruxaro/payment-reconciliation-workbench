package storage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/orivstelq/payment-reconciliation-workbench/internal/domain"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/money"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/reconciliation"
)

type RunInput struct {
	RelationshipID int64
	RuleID         int64
	From           time.Time
	To             time.Time
	Cutoff         int64
	Alternative    *domain.Rule
}
type Job struct {
	ID int64
	RunInput
	Actor   int64
	Attempt int
}

func Queue(ctx context.Context, tx pgx.Tx, actor int64, input RunInput) (int64, error) {
	if !validRange(input) || input.Cutoff != 0 || input.Alternative != nil {
		return 0, domain.ErrInvalid
	}
	rel, rule, err := Resolve(ctx, tx, input)
	if err != nil {
		return 0, err
	}
	if err := openRange(ctx, tx, rel.ID, input.From, input.To); err != nil {
		return 0, err
	}
	cutoff, err := Append(ctx, tx, actor, "run.queued", map[string]any{"relationship": rel.ID, "rule": rule.ID, "from": input.From, "to": input.To})
	if err != nil {
		return 0, err
	}
	var id int64
	err = tx.QueryRow(ctx, `INSERT INTO job(relationship_id,rule_id,requester,cutoff,date_from,date_to) VALUES($1,$2,$3,$4,$5,$6) RETURNING id`,
		rel.ID, rule.ID, actor, cutoff, input.From, input.To).Scan(&id)
	return id, err
}

func validRange(input RunInput) bool {
	return input.RelationshipID > 0 && !input.From.IsZero() && input.To.After(input.From) && input.To.Sub(input.From) <= 366*24*time.Hour
}

func Resolve(ctx context.Context, q Queryer, input RunInput) (domain.Relationship, domain.Rule, error) {
	var rel domain.Relationship
	var rule domain.Rule
	err := q.QueryRow(ctx, `SELECT r.id,r.entity_id,r.left_id,r.right_id,r.kind,r.currency,r.label,a.source_ref FROM relationship r JOIN account a ON a.id=r.left_id WHERE r.id=$1`, input.RelationshipID).
		Scan(&rel.ID, &rel.EntityID, &rel.LeftID, &rel.RightID, &rel.Kind, &rel.Currency, &rel.Label, &rel.LedgerScope)
	if err != nil {
		return rel, rule, err
	}
	err = q.QueryRow(ctx, `SELECT id,relationship_id,window_days,max_pool,max_subset,budget,business_days,holidays FROM rule
 WHERE relationship_id=$1 AND ($2::bigint=0 OR id=$2) ORDER BY id DESC LIMIT 1`, rel.ID, input.RuleID).
		Scan(&rule.ID, &rule.RelationshipID, &rule.WindowDays, &rule.MaxPool, &rule.MaxSubset, &rule.Budget, &rule.BusinessDays, &rule.Holidays)
	if err == nil && input.Alternative != nil {
		alt := *input.Alternative
		if !alt.Valid() {
			return rel, rule, domain.ErrInvalid
		}
		alt.ID, alt.RelationshipID = 0, rel.ID
		rule = alt
	}
	return rel, rule, err
}

func openRange(ctx context.Context, q Queryer, rel int64, from, to time.Time) error {
	var closed bool
	if err := q.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM close_period WHERE relationship_id=$1 AND state='closed' AND date_from<$3 AND date_to>$2)`, rel, from, to).Scan(&closed); err != nil {
		return err
	}
	if closed {
		return fmt.Errorf("%w: reconciliation intersects a closed period", domain.ErrConflict)
	}
	return nil
}

func (s *Store) Simulate(ctx context.Context, input RunInput) (reconciliation.Result, error) {
	if !validRange(input) {
		return reconciliation.Result{}, domain.ErrInvalid
	}
	rel, rule, err := Resolve(ctx, s.DB, input)
	if err != nil {
		return reconciliation.Result{}, err
	}
	head, err := Head(ctx, s.DB)
	if err != nil {
		return reconciliation.Result{}, err
	}
	if input.Cutoff < 0 || input.Cutoff > head.Sequence {
		return reconciliation.Result{}, domain.ErrInvalid
	}
	if input.Cutoff == 0 {
		input.Cutoff = head.Sequence
	}
	items, err := snapshot(ctx, s.DB, input, rel, rule)
	if err != nil {
		return reconciliation.Result{}, err
	}
	result := reconciliation.Run(ctx, rel, rule, items, input.From, input.To)
	if err := ctx.Err(); err != nil {
		return result, err
	}
	fees, err := s.feeFindings(ctx, items, input, rel, rule.ID)
	result.Findings = append(result.Findings, fees...)
	return result, err
}

func (s *Store) Compare(ctx context.Context, input RunInput) (map[string]any, error) {
	head, err := Head(ctx, s.DB)
	if err != nil {
		return nil, err
	}
	if input.Cutoff == 0 {
		input.Cutoff = head.Sequence
	}
	alternative := input.Alternative
	input.Alternative = nil
	before, err := s.Simulate(ctx, input)
	if err != nil {
		return nil, err
	}
	if alternative == nil {
		return map[string]any{"Cutoff": input.Cutoff, "Baseline": before}, nil
	}
	input.Alternative = alternative
	after, err := s.Simulate(ctx, input)
	if err != nil {
		return nil, err
	}
	return map[string]any{"Cutoff": input.Cutoff, "Baseline": before, "Alternative": after, "Comparison": reconciliation.CompareOutcomes(before, after)}, nil
}

func snapshot(ctx context.Context, q Queryer, input RunInput, rel domain.Relationship, rule domain.Rule) ([]reconciliation.Item, error) {
	expand := reconciliation.SearchWindow(rule)
	from := input.From.UTC().Truncate(24 * time.Hour).Add(-expand)
	to := input.To.Add(-time.Nanosecond).UTC().Truncate(24 * time.Hour).Add(24*time.Hour + expand)
	rows, err := q.Query(ctx, `WITH windowed AS MATERIALIZED (
	  SELECT id,account_id,payout FROM evidence e
  WHERE e.account_id IN($1,$2) AND e.currency=$3 AND e.audit_seq<=$4
   AND ($8<>'ledger_activity' OR e.category NOT IN ('payout_failed','payout_reversed')) AND
   (e.effective >= $5 AND e.effective < $6 OR
    (e.payout<>'' AND e.account_id=$7 AND EXISTS (
      SELECT 1 FROM evidence p WHERE p.account_id=e.account_id AND p.currency=e.currency AND p.payout=e.payout AND p.audit_seq<=$4
       AND p.effective >= $5 AND p.effective < $6 AND p.category='payout_initiated')))),
 payout_keys AS (SELECT DISTINCT account_id,payout FROM windowed WHERE payout<>''),
 scope AS (
  SELECT id FROM windowed
  UNION ALL
  SELECT f.id
  FROM payout_keys k JOIN evidence f ON f.account_id=k.account_id AND f.payout=k.payout AND f.currency=$3
  WHERE $8<>'ledger_activity' AND f.payout<>'' AND f.audit_seq<=$4 AND NOT f.quarantined AND f.category IN ('payout_failed','payout_reversed')
    AND NOT EXISTS (SELECT 1 FROM windowed w WHERE w.id=f.id)
 )
 SELECT e.id,e.body,e.account_id,e.import_id,e.ingested,e.audit_seq,COALESCE(a.used,0)::bigint
 FROM scope JOIN evidence e USING(id) LEFT JOIN LATERAL (
   SELECT sum(l.units) used FROM allocation l JOIN match_group m ON m.id=l.match_id
   WHERE l.evidence_id=e.id AND m.audit_seq<=$4 AND l.relationship_id IN(SELECT id FROM relationship WHERE kind=$8)
    AND NOT EXISTS (SELECT 1 FROM match_reversal r WHERE r.match_id=m.id AND r.audit_seq<=$4)
 ) a ON true ORDER BY e.id LIMIT 200001`, rel.LeftID, rel.RightID, rel.Currency, input.Cutoff, from, to,
		rel.LeftID, rel.Kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]reconciliation.Item, 0)
	for rows.Next() {
		var item reconciliation.Item
		var fields domain.Evidence
		var used int64
		if err := rows.Scan(&fields.ID, &item.Evidence, &fields.AccountID, &fields.ImportID, &fields.Ingested, &fields.Sequence, &used); err != nil {
			return nil, err
		}
		row := &item.Evidence
		row.ID, row.AccountID, row.ImportID, row.Ingested, row.Sequence = fields.ID, fields.AccountID, fields.ImportID, fields.Ingested, fields.Sequence
		side := "left"
		if (rel.LeftID != rel.RightID && row.AccountID == rel.RightID) || (rel.Kind == domain.ActivityPayout && row.Category == "payout_initiated") {
			side = "right"
		}
		capacity, _ := reconciliation.Capacity(rel.Kind, side, *row)
		if item.Remaining, err = money.Sub(capacity, used); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	if len(result) > 200000 {
		return nil, fmt.Errorf("%w: input exceeds the run limit; use a smaller date range", domain.ErrInvalid)
	}
	return result, rows.Err()
}

func CancelJob(ctx context.Context, tx pgx.Tx, actor, id int64) error {
	updated, err := tx.Exec(ctx, `UPDATE job SET cancelled=true,state='cancelled',lease_until=NULL WHERE id=$1 AND state IN ('queued','running')`, id)
	if err != nil {
		return err
	}
	if updated.RowsAffected() == 0 {
		return domain.ErrConflict
	}
	_, err = Append(ctx, tx, actor, "run.cancelled", map[string]any{"job": id})
	return err
}

func (s *Store) Claim(ctx context.Context) (Job, error) {
	var job Job
	_, err := s.DB.Exec(ctx, `UPDATE job SET state='failed',error='Retry limit reached after lease expiry',lease_until=NULL
  WHERE state='running' AND lease_until<=clock_timestamp() AND attempt=4`)
	if err != nil {
		return job, err
	}
	err = s.DB.QueryRow(ctx, `WITH candidate AS (
  SELECT id FROM job WHERE attempt<4 AND NOT cancelled AND ((state='queued' AND available_at<=clock_timestamp()) OR
   (state='running' AND lease_until<=clock_timestamp())) ORDER BY available_at,id FOR UPDATE SKIP LOCKED LIMIT 1
 )
 UPDATE job j SET state='running',attempt=attempt+1,lease_until=clock_timestamp()+interval '20 seconds',progress=10
 FROM candidate c WHERE j.id=c.id RETURNING j.id,j.relationship_id,j.rule_id,j.requester,j.cutoff,j.date_from,j.date_to,j.attempt`).
		Scan(&job.ID, &job.RelationshipID, &job.RuleID, &job.Actor, &job.Cutoff, &job.From, &job.To, &job.Attempt)
	return job, err
}

func (s *Store) renew(ctx context.Context, job Job, progress int) bool {
	tag, err := s.DB.Exec(ctx, `UPDATE job SET lease_until=clock_timestamp()+interval '20 seconds',progress=greatest(progress,$3)
  WHERE id=$1 AND attempt=$2 AND state='running' AND NOT cancelled AND lease_until>clock_timestamp()`, job.ID, job.Attempt, progress)
	return err == nil && tag.RowsAffected() == 1
}

func (s *Store) Work(ctx context.Context, log *slog.Logger) {
	tick := time.NewTicker(550 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		job, err := s.Claim(ctx)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			log.Warn("job claim failed")
			continue
		}
		started := time.Now()
		err = s.execute(ctx, job)
		if err == nil {
			log.Info("reconciliation completed", "job", job.ID, "duration_ms", time.Since(started).Milliseconds())
			continue
		}
		if errors.Is(err, domain.ErrLease) || ctx.Err() != nil {
			continue
		}
		retry := !errors.Is(err, domain.ErrConflict) && !errors.Is(err, domain.ErrInvalid) && job.Attempt < 4
		message := "Reconciliation could not complete"
		if errors.Is(err, domain.ErrConflict) {
			message = "Evidence, allocation or close state changed after this run was queued. Start a new run."
		}
		if errors.Is(err, domain.ErrInvalid) {
			message = "Input exceeds the run scope or the computation limit. Use a smaller date range."
		}
		_, _ = s.DB.Exec(ctx, `UPDATE job SET state=CASE WHEN $3 THEN 'queued' ELSE 'failed' END,lease_until=NULL,available_at=clock_timestamp()+interval '3 seconds',error=$4
   WHERE id=$1 AND attempt=$2 AND state='running' AND lease_until>clock_timestamp()`, job.ID, job.Attempt, retry, message)
		log.Warn("reconciliation unsuccessful", "job", job.ID, "attempt", job.Attempt, "retry", retry)
	}
}

func (s *Store) execute(parent context.Context, job Job) error {
	ctx, cancel := context.WithTimeout(parent, 45*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(5 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if !s.renew(ctx, job, 30) {
					cancel()
					return
				}
			}
		}
	}()
	defer func() { cancel(); <-done }()
	rel, rule, err := Resolve(ctx, s.DB, job.RunInput)
	if err != nil {
		return err
	}
	items, err := snapshot(ctx, s.DB, job.RunInput, rel, rule)
	if err != nil {
		return err
	}
	result := reconciliation.Run(ctx, rel, rule, items, job.From, job.To)
	if ctx.Err() != nil {
		return fmt.Errorf("%w: run computation expired", domain.ErrInvalid)
	}
	fees, err := s.feeFindings(ctx, items, job.RunInput, rel, rule.ID)
	if err != nil {
		return err
	}
	result.Findings = append(result.Findings, fees...)
	return s.CommitJob(ctx, job, rel, result)
}

func (s *Store) CommitJob(ctx context.Context, job Job, rel domain.Relationship, result reconciliation.Result) error {
	return s.Write(ctx, func(tx pgx.Tx) error {
		var active bool
		// The writer lock serializes financial writes. Holding the job row here
		// would prevent the separate heartbeat from renewing during a long commit.
		err := tx.QueryRow(ctx, `SELECT coalesce(state='running' AND attempt=$2 AND lease_until>clock_timestamp() AND NOT cancelled,false)
 FROM job WHERE id=$1`, job.ID, job.Attempt).Scan(&active)
		if err != nil {
			return err
		}
		if !active {
			return domain.ErrLease
		}
		if err := openRange(ctx, tx, rel.ID, job.From, job.To); err != nil {
			return err
		}
		var changed bool
		err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM evidence WHERE account_id IN ($1,$2) AND currency=$3 AND audit_seq>$4
     AND ($5<>'ledger_activity' OR category NOT IN ('payout_failed','payout_reversed')))
    OR EXISTS(SELECT 1 FROM match_group g JOIN relationship r ON r.id=g.relationship_id WHERE r.kind=$5 AND (r.left_id IN($1,$2) OR r.right_id IN($1,$2)) AND g.audit_seq>$4)
    OR EXISTS(SELECT 1 FROM match_reversal v JOIN match_group g ON g.id=v.match_id JOIN relationship r ON r.id=g.relationship_id WHERE r.kind=$5 AND (r.left_id IN($1,$2) OR r.right_id IN($1,$2)) AND v.audit_seq>$4)
    OR EXISTS(SELECT 1 FROM fee_schedule WHERE account_id IN ($1,$2) AND currency=$3 AND audit_seq>$4)`,
			rel.LeftID, rel.RightID, rel.Currency, job.Cutoff, rel.Kind).Scan(&changed)
		if err != nil {
			return err
		}
		if changed {
			return domain.ErrConflict
		}
		summary := map[string]any{"job": job.ID, "matches": len(result.Matches), "findings": len(result.Findings), "cutoff": job.Cutoff,
			"currency": rel.Currency, "balances": result.Balances}
		seq, err := Append(ctx, tx, job.Actor, "run.completed", summary)
		if err != nil {
			return err
		}
		for _, match := range result.Matches {
			if _, err := commitMatch(ctx, tx, rel.ID, job.ID, seq, match); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE exception x SET status='resolved',updated_at=clock_timestamp()
    FROM evidence e WHERE x.relationship_id=$1 AND x.evidence_id=e.id AND x.status IN ('open','investigating')
    AND x.kind <> 'late_arriving_evidence' AND e.effective>=$2 AND e.effective<$3`, rel.ID, job.From, job.To); err != nil {
			return err
		}
		for _, finding := range result.Findings {
			if _, err := tx.Exec(ctx, `INSERT INTO run_finding(job_id,audit_seq,evidence_id,kind,severity,detail) VALUES($1,$2,$3,$4,$5,$6)`,
				job.ID, seq, finding.EvidenceID, finding.Kind, finding.Severity, finding.Trace); err != nil {
				return err
			}
			key := fmt.Sprintf("run:%d:%d:%s", rel.ID, finding.EvidenceID, finding.Kind)
			_, err := tx.Exec(ctx, `INSERT INTO exception(scope_key,relationship_id,evidence_id,kind,severity,detail)
    VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT(scope_key) DO UPDATE SET detail=excluded.detail,severity=excluded.severity,
    updated_at=clock_timestamp(),status=CASE WHEN exception.status='resolved' AND exception.detail=excluded.detail AND EXISTS(
      SELECT 1 FROM journal j JOIN proposal p ON p.id=j.proposal_id WHERE p.exception_id=exception.id
      AND j.reversal_of IS NULL AND NOT EXISTS(SELECT 1 FROM journal rev WHERE rev.reversal_of=j.id))
      THEN 'resolved' WHEN exception.status='resolved' THEN 'open' ELSE exception.status END`,
				key, rel.ID, finding.EvidenceID, finding.Kind, finding.Severity, finding.Trace)
			if err != nil {
				return err
			}
		}
		tag, err := tx.Exec(ctx, `UPDATE job SET state='succeeded',progress=100,lease_until=NULL,error='',result=$3
 WHERE id=$1 AND attempt=$2 AND state='running' AND NOT cancelled AND lease_until>clock_timestamp()`,
			job.ID, job.Attempt, summary)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return domain.ErrLease
		}
		return nil
	})
}

func commitMatch(ctx context.Context, tx pgx.Tx, rel, job, seq int64, match domain.Match) (int64, error) {
	var id int64
	err := tx.QueryRow(ctx, `INSERT INTO match_group(relationship_id,job_id,audit_seq,trace) VALUES($1,NULLIF($2,0),$3,$4) RETURNING id`, rel, job, seq, match.Trace).Scan(&id)
	if err != nil {
		return 0, err
	}
	legs := append([]domain.Leg{}, match.Legs...)
	sort.Slice(legs, func(i, j int) bool { return legs[i].EvidenceID < legs[j].EvidenceID })
	batch := &pgx.Batch{}
	for _, leg := range legs {
		batch.Queue(`INSERT INTO allocation VALUES($1,$2,$3,$4,$5)`, id, rel, leg.EvidenceID, leg.Side, leg.Units)
	}
	err = tx.SendBatch(ctx, batch).Close()
	return id, err
}

func feeCategory(category string) bool {
	switch category {
	case "charge_captured", "refund_issued", "refund_reversed", "dispute_fee":
		return true
	default:
		return false
	}
}

func (s *Store) feeFindings(ctx context.Context, items []reconciliation.Item, input RunInput, rel domain.Relationship, ruleID int64) ([]domain.Finding, error) {
	if rel.Kind != domain.LedgerActivity {
		return nil, nil
	}
	rows, err := s.DB.Query(ctx, `SELECT id,category,effective_from,terms FROM fee_schedule WHERE account_id=$1 AND currency=$2 AND audit_seq<=$3 ORDER BY effective_from DESC`, rel.RightID, rel.Currency, input.Cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type schedule struct {
		id        int64
		effective time.Time
		terms     money.Fee
	}
	schedules := map[string][]schedule{}
	for rows.Next() {
		var next schedule
		var category string
		if err := rows.Scan(&next.id, &category, &next.effective, &next.terms); err != nil {
			return nil, err
		}
		schedules[category] = append(schedules[category], next)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var findings []domain.Finding
	for _, item := range items {
		v := item.Evidence
		if v.AccountID != rel.RightID || !feeCategory(v.Category) || v.SourceCategory == "partial_capture_reversal" ||
			v.Effective.Before(input.From) || !v.Effective.Before(input.To) || v.Quarantined {
			continue
		}
		kind := ""
		if v.Category == "charge_captured" {
			kind = "missing_fee_schedule"
		}
		trace := domain.Trace{RuleID: ruleID, Pass: "contract_fee", LeftAmount: fmt.Sprint(v.Fee), Outcome: "unresolved", Provenance: "processor_fee", EvidenceIDs: []int64{v.ID}}
		for _, schedule := range schedules[v.Category] {
			if schedule.effective.After(v.Effective) {
				continue
			}
			trace.FeeScheduleID = schedule.id
			basis, observed := v.Gross, v.Fee
			if v.Category == "dispute_fee" {
				basis = 0
				// A standalone fee debits the processor balance when the contract charges it.
				fee, amountErr := money.Sub(0, v.Net)
				if amountErr != nil {
					kind = "fee_calculation_out_of_range"
					break
				}
				observed = fee
			}
			trace.LeftAmount = fmt.Sprint(observed)
			expected, err := schedule.terms.Expected(basis)
			if err != nil {
				kind = "fee_calculation_out_of_range"
				break
			}
			trace.RightAmount = fmt.Sprint(expected)
			trace.Predicates = []string{schedule.terms.Rounding, "effective account contract"}
			kind = "fee_variance"
			if expected == observed {
				kind = ""
			}
			break
		}
		if kind != "" {
			findings = append(findings, domain.Finding{Kind: kind, Severity: "warning", EvidenceID: v.ID, Trace: trace})
		}
	}
	return findings, nil
}
