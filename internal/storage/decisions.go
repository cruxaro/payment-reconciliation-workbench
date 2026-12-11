package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/orivstelq/payment-reconciliation-workbench/internal/domain"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/money"
)

type ProposalInput struct {
	Kind           string
	ExceptionID    int64
	RelationshipID int64
	Rationale      string
	Currency       string
	Debit          string
	Credit         string
	Amount         string
	OriginalID     int64
	Legs           []domain.Leg
}

type proposalRecord struct {
	ProposalInput
	FindingDigest string `json:",omitempty"`
	JournalUnits  int64  `json:",string,omitempty"`
}

func rationale(s string) bool { return len(strings.TrimSpace(s)) >= 3 && len(s) <= 1000 }

func Propose(ctx context.Context, tx pgx.Tx, actor int64, input ProposalInput) (int64, error) {
	if !rationale(input.Rationale) {
		return 0, domain.ErrInvalid
	}
	if err := activeMaker(ctx, tx, actor); err != nil {
		return 0, err
	}
	if err := validateDecisionTarget(ctx, tx, &input, false); err != nil {
		return 0, err
	}
	record := proposalRecord{ProposalInput: input}
	if input.Kind == "journal" {
		units, err := money.Parse(input.Currency, input.Amount)
		if err != nil {
			return 0, err
		}
		record.JournalUnits = units
	}
	if input.ExceptionID > 0 {
		if err := tx.QueryRow(ctx, `SELECT encode(sha256(convert_to(detail::text,'UTF8')),'hex') FROM exception WHERE id=$1`, input.ExceptionID).Scan(&record.FindingDigest); err != nil {
			return 0, err
		}
		if _, err := tx.Exec(ctx, `UPDATE exception SET status='pending_approval',updated_at=clock_timestamp() WHERE id=$1`, input.ExceptionID); err != nil {
			return 0, err
		}
	}
	seq, err := Append(ctx, tx, actor, "decision.proposed", record)
	if err != nil {
		return 0, err
	}
	var id int64
	err = tx.QueryRow(ctx, `INSERT INTO proposal(kind,exception_id,relationship_id,maker,audit_seq,rationale,details)
  VALUES($1,NULLIF($2,0),NULLIF($3,0),$4,$5,$6,$7) RETURNING id`, input.Kind, input.ExceptionID, input.RelationshipID, actor, seq, input.Rationale, record).Scan(&id)
	return id, err
}

type Decision struct {
	Approve   bool
	Rationale string
}

func Decide(ctx context.Context, tx pgx.Tx, checker, id int64, decision Decision) error {
	if !rationale(decision.Rationale) {
		return domain.ErrInvalid
	}
	var maker int64
	var input proposalRecord
	var prior bool
	err := tx.QueryRow(ctx, `SELECT maker,details,EXISTS(SELECT 1 FROM approval WHERE proposal_id=p.id) FROM proposal p WHERE p.id=$1`, id).Scan(&maker, &input, &prior)
	if err != nil {
		return err
	}
	if maker == checker {
		return domain.ErrForbidden
	}
	if prior {
		return domain.ErrConflict
	}
	if decision.Approve {
		if err := activeMaker(ctx, tx, maker); err != nil {
			return err
		}
		if err := validateDecisionTarget(ctx, tx, &input.ProposalInput, true); err != nil {
			return err
		}
		if input.ExceptionID > 0 {
			var current bool
			err := tx.QueryRow(ctx, `SELECT NOT EXISTS(SELECT 1 FROM proposal later WHERE later.exception_id=x.id AND later.id>$1)
    AND CASE WHEN $3::text='' THEN x.updated_at<=ev.occurred_at ELSE $3=encode(sha256(convert_to(x.detail::text,'UTF8')),'hex') END
    FROM proposal p JOIN exception x ON x.id=p.exception_id JOIN audit_event ev ON ev.seq=p.audit_seq WHERE p.id=$1 AND x.id=$2`,
				id, input.ExceptionID, input.FindingDigest).Scan(&current)
			if err != nil {
				return err
			}
			if !current {
				return domain.ErrConflict
			}
		}
		if input.Kind == "reopen" {
			var superseded bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM close_snapshot s JOIN proposal p ON p.id=$1
    WHERE s.period_id=$2 AND s.audit_seq>p.audit_seq)`, id, input.OriginalID).Scan(&superseded); err != nil {
				return err
			}
			if superseded {
				return domain.ErrConflict
			}
		}
	}
	seq, err := Append(ctx, tx, checker, "decision.checked", map[string]any{"proposal": id, "approved": decision.Approve, "rationale": decision.Rationale, "kind": input.Kind})
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO approval VALUES($1,$2,$3,$4,$5,$6)`, id, maker, checker, decision.Approve, decision.Rationale, seq); err != nil {
		return err
	}
	if decision.Approve {
		switch input.Kind {
		case "journal":
			units, _ := money.Parse(input.Currency, input.Amount)
			if _, err := tx.Exec(ctx, `INSERT INTO journal(proposal_id,audit_seq,currency,debit,credit,units) VALUES($1,$2,$3,$4,$5,$6)`,
				id, seq, input.Currency, input.Debit, input.Credit, units); err != nil {
				return err
			}
		case "journal_reversal":
			var exceptionID int64
			err := tx.QueryRow(ctx, `INSERT INTO journal(proposal_id,audit_seq,currency,debit,credit,units,reversal_of)
    SELECT $1,$2,currency,credit,debit,units,id FROM journal WHERE id=$3 AND reversal_of IS NULL RETURNING
    coalesce((SELECT exception_id FROM proposal WHERE id=(SELECT proposal_id FROM journal WHERE id=$3)),0)`, id, seq, input.OriginalID).Scan(&exceptionID)
			if err != nil {
				return err
			}
			if exceptionID > 0 {
				if _, err := tx.Exec(ctx, `UPDATE exception SET status='open',updated_at=clock_timestamp() WHERE id=$1 AND status='resolved'`, exceptionID); err != nil {
					return err
				}
			}
		case "manual_match":
			match := domain.Match{Legs: input.Legs, Trace: domain.Trace{Pass: "manual", Outcome: "matched", Provenance: "independent_approval", Predicates: []string{"signed capacity", "currency and account scope", "independent approval"}}}
			if _, err := commitMatch(ctx, tx, input.RelationshipID, 0, seq, match); err != nil {
				return err
			}
		case "match_reversal":
			if _, err := tx.Exec(ctx, `INSERT INTO match_reversal VALUES($1,$2,$3)`, input.OriginalID, seq, input.Rationale); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE exception x SET status='open',updated_at=clock_timestamp()
    FROM match_group g JOIN approval a ON a.audit_seq=g.audit_seq JOIN proposal p ON p.id=a.proposal_id
    WHERE g.id=$1 AND p.kind='manual_match' AND x.id=p.exception_id AND x.status='resolved'`, input.OriginalID); err != nil {
				return err
			}
		case "reopen":
			tag, err := tx.Exec(ctx, `UPDATE close_period SET state='open' WHERE id=$1 AND state='closed'`, input.OriginalID)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return domain.ErrConflict
			}
		}
	}
	if input.ExceptionID > 0 {
		status := "open"
		if decision.Approve && input.Kind == "journal" {
			status = "resolved"
		}
		if decision.Approve && input.Kind == "manual_match" {
			var remaining bool
			err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM exception x JOIN evidence e ON e.id=x.evidence_id
    CROSS JOIN LATERAL close_unallocated(x.relationship_id,e.effective,e.effective+interval '1 microsecond') a
    WHERE x.id=$1 AND a.evidence_id=e.id)`, input.ExceptionID).Scan(&remaining)
			if err != nil {
				return err
			}
			if !remaining {
				status = "resolved"
			}
		}
		_, err = tx.Exec(ctx, `UPDATE exception x SET status=$2,updated_at=clock_timestamp()
   WHERE x.id=$1 AND x.status='pending_approval' AND NOT EXISTS(
    SELECT 1 FROM proposal p WHERE p.exception_id=x.id AND p.id<>$3 AND NOT EXISTS(
     SELECT 1 FROM approval a WHERE a.proposal_id=p.id))`, input.ExceptionID, status, id)
	}
	return err
}

type ExceptionChange struct {
	Note    string
	OwnerID *int64
}

func Investigate(ctx context.Context, tx pgx.Tx, actor, id int64, input ExceptionChange) error {
	if !rationale(input.Note) {
		return domain.ErrInvalid
	}
	if input.OwnerID != nil && *input.OwnerID < 0 {
		return domain.ErrInvalid
	}
	tag, err := tx.Exec(ctx, `UPDATE exception SET owner_id=CASE WHEN $2::bigint IS NULL THEN owner_id ELSE NULLIF($2,0) END,
  status=CASE WHEN status='open' THEN 'investigating' ELSE status END,updated_at=clock_timestamp() WHERE id=$1`, id, input.OwnerID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return domain.ErrNotFound
	}
	seq, err := Append(ctx, tx, actor, "exception.investigated", map[string]any{"exception": id, "assigned_to": input.OwnerID, "note": input.Note})
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO exception_note(exception_id,audit_seq,note) VALUES($1,$2,$3)`, id, seq, input.Note)
	return err
}

func NewPeriod(ctx context.Context, tx pgx.Tx, actor int64, input RunInput) (int64, error) {
	if !validRange(input) {
		return 0, domain.ErrInvalid
	}
	var intersects bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM close_period WHERE relationship_id=$1 AND date_from<$3 AND date_to>$2)`, input.RelationshipID, input.From, input.To).Scan(&intersects); err != nil {
		return 0, err
	}
	if intersects {
		return 0, domain.ErrConflict
	}
	var id int64
	err := tx.QueryRow(ctx, `INSERT INTO close_period(relationship_id,date_from,date_to) VALUES($1,$2,$3) RETURNING id`, input.RelationshipID, input.From, input.To).Scan(&id)
	if err != nil {
		return 0, err
	}
	_, err = Append(ctx, tx, actor, "period.created", map[string]any{"period": id, "relationship": input.RelationshipID, "from": input.From, "to": input.To})
	return id, err
}

type PeriodCheck struct {
	State    string
	Blockers []string
}

func CheckPeriod(ctx context.Context, q Queryer, id int64) (PeriodCheck, RunInput, error) {
	check := PeriodCheck{Blockers: []string{}}
	var input RunInput
	err := q.QueryRow(ctx, `SELECT relationship_id,date_from,date_to,state FROM close_period WHERE id=$1`, id).Scan(&input.RelationshipID, &input.From, &input.To, &check.State)
	if err != nil {
		return check, input, err
	}
	if check.State == "closed" {
		return check, input, nil
	}
	var exceptions, importIssues, evidence, unreviewed int
	var run, legacyImbalance bool
	err = q.QueryRow(ctx, `WITH scope AS (
  SELECT e.id,e.audit_seq,e.import_id,e.account_id,e.currency,e.payout,e.category,e.effective,r.kind
   FROM evidence e JOIN relationship r ON r.id=$1 AND e.account_id IN(r.left_id,r.right_id) AND e.currency=r.currency
   WHERE e.effective>=$2 AND e.effective<$3 AND (r.kind<>'ledger_activity' OR e.category NOT IN ('payout_failed','payout_reversed'))
 ) SELECT (SELECT count(*) FROM scope),
  (SELECT count(*) FROM exception x JOIN scope s ON s.id=x.evidence_id WHERE x.relationship_id=$1 AND x.status<>'resolved'),
  (SELECT count(*) FROM exception x WHERE x.relationship_id IS NULL AND x.status<>'resolved' AND
    (x.evidence_id IN(SELECT id FROM scope) OR (x.evidence_id IS NULL AND x.import_id IN(
      SELECT import_id FROM scope UNION SELECT i.import_id FROM import_repeat i JOIN scope s ON s.id=i.evidence_id
      UNION SELECT h.import_id FROM historical_import_scope h JOIN import_batch old ON old.id=h.import_id
        JOIN relationship owner_rel ON owner_rel.id=$1 AND old.account_id IN(owner_rel.left_id,owner_rel.right_id)
     )))),
  (SELECT count(*) FROM close_unallocated($1,$2,$3) WHERE review_entry_id IS NULL),
  EXISTS(SELECT 1 FROM relationship r JOIN historical_ledger_imbalance h ON h.account_id=r.left_id AND h.currency=r.currency
   JOIN evidence e ON e.account_id=h.account_id AND e.currency=h.currency AND e.body->>'Journal'=h.journal
   WHERE r.id=$1 AND r.kind='ledger_activity' AND e.id<=h.last_evidence_id AND e.effective>=$2 AND e.effective<$3
    AND e.source_namespace='ledger' AND e.category='ledger_posting' AND NOT e.quarantined),
  EXISTS(SELECT 1 FROM job WHERE relationship_id=$1 AND state='succeeded' AND date_from<=$2 AND date_to>=$3
    AND cutoff>=greatest(
      (SELECT coalesce(max(audit_seq),0) FROM scope),
      (SELECT coalesce(max(f.audit_seq),0) FROM scope s JOIN evidence f
       ON f.account_id=s.account_id AND f.currency=s.currency AND f.payout=s.payout
       WHERE s.kind<>'ledger_activity' AND s.payout<>'' AND f.payout<>'' AND f.category IN ('payout_failed','payout_reversed') AND NOT f.quarantined),
      (SELECT coalesce(max(f.audit_seq),0) FROM fee_schedule f JOIN relationship r ON r.id=$1 AND r.kind='ledger_activity'
       WHERE f.account_id=r.right_id AND f.currency=r.currency AND EXISTS (SELECT 1 FROM scope s
        WHERE s.account_id=f.account_id AND s.category=f.category AND s.effective>=f.effective_from)),
      (SELECT coalesce(max(v.audit_seq),0) FROM match_reversal v
       JOIN allocation a ON a.match_id=v.match_id JOIN scope s ON s.id=a.evidence_id WHERE EXISTS(SELECT 1 FROM relationship a_rel JOIN relationship owner ON owner.id=$1 AND owner.kind=a_rel.kind WHERE a_rel.id=a.relationship_id))
    ))`,
		input.RelationshipID, input.From, input.To).Scan(&evidence, &exceptions, &importIssues, &unreviewed, &legacyImbalance, &run)
	if err != nil {
		return check, input, err
	}
	if evidence == 0 {
		check.Blockers = append(check.Blockers, "No evidence in this account and currency period")
	}
	if !run {
		check.Blockers = append(check.Blockers, "A completed reconciliation run must cover current evidence for the period")
	}
	if exceptions > 0 {
		check.Blockers = append(check.Blockers, fmt.Sprintf("%d relationship exceptions remain open", exceptions))
	}
	if importIssues > 0 {
		check.Blockers = append(check.Blockers, fmt.Sprintf("%d source exceptions remain open", importIssues))
	}
	if legacyImbalance {
		check.Blockers = append(check.Blockers, "The period contains a historical ledger journal with a nonzero signed balance")
	}
	if unreviewed > 0 {
		check.Blockers = append(check.Blockers, fmt.Sprintf("%d evidence records have unreviewed unallocated amounts", unreviewed))
	}
	return check, input, nil
}

func PreparePeriod(ctx context.Context, tx pgx.Tx, actor, id int64) (PeriodCheck, error) {
	check, _, err := CheckPeriod(ctx, tx, id)
	if err != nil {
		return check, err
	}
	if check.State != "open" {
		return check, domain.ErrConflict
	}
	_, err = tx.Exec(ctx, `UPDATE close_period SET state='prepared' WHERE id=$1`, id)
	if err != nil {
		return check, err
	}
	_, err = Append(ctx, tx, actor, "period.prepared", map[string]any{"period": id, "blockers": check.Blockers})
	check.State = "prepared"
	return check, err
}

func ClosePeriod(ctx context.Context, tx pgx.Tx, actor, id int64) (PeriodCheck, error) {
	check, input, err := CheckPeriod(ctx, tx, id)
	if err != nil {
		return check, err
	}
	if check.State != "prepared" || len(check.Blockers) > 0 {
		return check, fmt.Errorf("%w: %s", domain.ErrConflict, strings.Join(check.Blockers, ". "))
	}
	head, err := Head(ctx, tx)
	if err != nil {
		return check, err
	}
	input.Cutoff = head.Sequence
	body, err := collectClose(ctx, tx, id, input)
	if err != nil {
		return check, err
	}
	digest, err := canonicalDigest(body)
	if err != nil {
		return check, err
	}
	seq, err := Append(ctx, tx, actor, "period.closed", map[string]any{"period": id, "cutoff": head.Sequence, "snapshot_sha256": digest})
	if err != nil {
		return check, err
	}
	checkpoint, err := Head(ctx, tx)
	if err != nil {
		return check, err
	}
	if err := writeEvidenceBundle(ctx, tx, io.Discard, body, checkpoint); err != nil {
		return check, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO close_snapshot(period_id,cutoff,audit_seq,body) VALUES($1,$2,$3,$4)`, id, head.Sequence, seq, body); err != nil {
		return check, err
	}
	_, err = tx.Exec(ctx, `UPDATE close_period SET state='closed' WHERE id=$1`, id)
	check.State = "closed"
	return check, err
}

func AuditCheck(ctx context.Context, s *Store) (map[string]any, error) {
	head, err := Head(ctx, s.DB)
	if err != nil {
		return nil, err
	}
	err = verifyStoredChain(ctx, s.DB, head)
	if err != nil {
		return nil, errors.New("audit chain failed verification")
	}
	return map[string]any{"verified": true, "checkpoint": head, "verified_at": time.Now().UTC()}, nil
}
