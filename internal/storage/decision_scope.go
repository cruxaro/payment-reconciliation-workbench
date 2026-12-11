package storage

import (
	"context"
	"errors"
	"math/big"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/domain"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/ingestion"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/money"
)

func activeMaker(ctx context.Context, tx pgx.Tx, actor int64) error {
	var allowed bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM app_user WHERE id=$1 AND active
  AND role IN ('operator','administrator'))`, actor).Scan(&allowed); err != nil {
		return err
	}
	if !allowed {
		return domain.ErrForbidden
	}
	return nil
}

func validateDecisionTarget(ctx context.Context, tx pgx.Tx, input *ProposalInput, approving bool) error {
	if input.ExceptionID < 0 || input.RelationshipID < 0 || input.OriginalID < 0 {
		return domain.ErrInvalid
	}
	journalFields := input.Currency != "" || input.Amount != "" || input.Debit != "" || input.Credit != ""
	switch input.Kind {
	case "journal":
		if input.ExceptionID == 0 || input.OriginalID != 0 || len(input.Legs) != 0 ||
			ingestion.Ref(input.Debit) == "" || ingestion.Ref(input.Credit) == "" || input.Debit == input.Credit {
			return domain.ErrInvalid
		}
	case "manual_match":
		if input.RelationshipID == 0 || input.OriginalID != 0 || journalFields || len(input.Legs) < 2 || len(input.Legs) > 60 {
			return domain.ErrInvalid
		}
		if err := validateProposedLegs(ctx, tx, input.RelationshipID, input.Legs); err != nil {
			return err
		}
	case "journal_reversal", "match_reversal", "reopen":
		if input.OriginalID == 0 || input.ExceptionID != 0 || input.RelationshipID != 0 || journalFields || len(input.Legs) != 0 {
			return domain.ErrInvalid
		}
		return validateOriginal(ctx, tx, input.Kind, input.OriginalID)
	default:
		return domain.ErrInvalid
	}
	if input.ExceptionID == 0 {
		return nil
	}

	var status, kind, currency string
	var relation, evidence int64
	var closed bool
	err := tx.QueryRow(ctx, `SELECT x.status,x.kind,e.currency,coalesce(x.relationship_id,0),e.id,
  journal_evidence_closed(x.relationship_id,e.id)
  FROM exception x JOIN evidence e ON e.id=x.evidence_id LEFT JOIN relationship r ON r.id=x.relationship_id
  WHERE x.id=$1 AND (x.relationship_id IS NULL OR (e.account_id IN(r.left_id,r.right_id) AND e.currency=r.currency))`, input.ExceptionID).
		Scan(&status, &kind, &currency, &relation, &evidence, &closed)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrInvalid
	}
	if err != nil {
		return err
	}
	if closed || (approving && status != "pending_approval") || (!approving && status != "open" && status != "investigating") {
		return domain.ErrConflict
	}
	if input.RelationshipID != 0 && input.RelationshipID != relation {
		return domain.ErrInvalid
	}
	input.RelationshipID = relation

	switch input.Kind {
	case "manual_match":
		if kind == "fee_variance" || kind == "missing_fee_schedule" || kind == "fee_calculation_out_of_range" ||
			!slices.ContainsFunc(input.Legs, func(leg domain.Leg) bool { return leg.EvidenceID == evidence }) {
			return domain.ErrInvalid
		}
	case "journal":
		units, err := money.Parse(input.Currency, input.Amount)
		if err != nil || units <= 0 || input.Currency != currency || kind == "missing_fee_schedule" || kind == "fee_calculation_out_of_range" {
			return domain.ErrInvalid
		}
		return validateJournalUnits(ctx, tx, input.ExceptionID, units)
	}
	return nil
}

// The matching engine and close use the same stage-wide signed remainder.
func validateProposedLegs(ctx context.Context, tx pgx.Tx, relation int64, legs []domain.Leg) error {
	seen := make(map[int64]bool, len(legs))
	var left, right big.Int
	var hasLeft, hasRight bool
	for _, leg := range legs {
		if leg.EvidenceID <= 0 || seen[leg.EvidenceID] || leg.Units == 0 {
			return domain.ErrInvalid
		}
		seen[leg.EvidenceID] = true
		switch leg.Side {
		case "left":
			hasLeft = true
			left.Add(&left, big.NewInt(leg.Units))
		case "right":
			hasRight = true
			right.Add(&right, big.NewInt(leg.Units))
		default:
			return domain.ErrInvalid
		}
	}
	if !hasLeft || !hasRight || left.Cmp(&right) != 0 {
		return domain.ErrInvalid
	}
	var valid bool
	err := tx.QueryRow(ctx, `SELECT NOT EXISTS(
  SELECT 1 FROM jsonb_to_recordset($2) AS leg("EvidenceID" bigint,"Side" text,"Units" bigint)
  LEFT JOIN evidence e ON e.id=leg."EvidenceID"
  LEFT JOIN LATERAL (SELECT a.side,a.units FROM close_unallocated($1,e.effective,e.effective+interval '1 microsecond') a WHERE a.evidence_id=e.id) available ON true
  WHERE available.units IS NULL OR available.side<>leg."Side" OR sign(available.units)<>sign(leg."Units")
   OR abs(available.units)<abs(leg."Units"::numeric) OR e.category='bank_fee'
   OR decision_evidence_closed($1,e.id)
   OR EXISTS (SELECT 1 FROM relationship r JOIN evidence f ON f.account_id=e.account_id AND f.currency=e.currency
    AND f.payout=e.payout AND f.payout<>'' AND f.category IN ('payout_failed','payout_reversed') AND NOT f.quarantined
    WHERE r.id=$1 AND r.kind<>'ledger_activity'))`, relation, legs).Scan(&valid)
	if err != nil {
		return err
	}
	if !valid {
		return domain.ErrConflict
	}
	return nil
}

func validateJournalUnits(ctx context.Context, tx pgx.Tx, exception, units int64) error {
	var valid bool
	err := tx.QueryRow(ctx, `SELECT coalesce($2::numeric=abs(CASE
  WHEN x.kind='fee_variance' AND x.detail->>'FeeScheduleID'=(
   SELECT f.id::text FROM fee_schedule f WHERE f.account_id=e.account_id AND f.currency=e.currency
    AND f.category=e.category AND f.effective_from<=e.effective ORDER BY f.effective_from DESC LIMIT 1)
   THEN (x.detail->>'LeftAmount')::numeric-(x.detail->>'RightAmount')::numeric
  WHEN x.kind='fee_variance' THEN NULL
  WHEN x.relationship_id IS NULL THEN e.net::numeric
  ELSE (SELECT a.units FROM close_unallocated(x.relationship_id,e.effective,e.effective+interval '1 microsecond') a WHERE a.evidence_id=e.id)
 END),false) AND NOT EXISTS(
  SELECT 1 FROM exception related JOIN proposal p ON p.exception_id=related.id JOIN journal j ON j.proposal_id=p.id
  WHERE related.evidence_id=e.id AND related.relationship_id IS NOT DISTINCT FROM x.relationship_id
   AND (related.kind='fee_variance')=(x.kind='fee_variance') AND j.reversal_of IS NULL
   AND NOT EXISTS(SELECT 1 FROM journal rev WHERE rev.reversal_of=j.id))
 FROM exception x JOIN evidence e ON e.id=x.evidence_id WHERE x.id=$1`, exception, units).Scan(&valid)
	if err != nil {
		return err
	}
	if !valid {
		return domain.ErrConflict
	}
	return nil
}

func validateOriginal(ctx context.Context, tx pgx.Tx, kind string, id int64) error {
	var query string
	switch kind {
	case "journal_reversal":
		query = `SELECT j.reversal_of IS NULL AND NOT EXISTS(SELECT 1 FROM journal rev WHERE rev.reversal_of=j.id)
  AND NOT journal_evidence_closed(x.relationship_id,x.evidence_id)
  FROM journal j JOIN proposal p ON p.id=j.proposal_id JOIN exception x ON x.id=p.exception_id WHERE j.id=$1`
	case "match_reversal":
		query = `SELECT NOT EXISTS(SELECT 1 FROM match_reversal WHERE match_id=g.id) AND NOT EXISTS(
   SELECT 1 FROM allocation a WHERE a.match_id=g.id AND decision_evidence_closed(g.relationship_id,a.evidence_id))
  FROM match_group g WHERE g.id=$1`
	case "reopen":
		query = `SELECT state='closed' FROM close_period WHERE id=$1`
	}
	var valid bool
	if err := tx.QueryRow(ctx, query, id).Scan(&valid); err != nil {
		return err
	}
	if !valid {
		return domain.ErrConflict
	}
	return nil
}
