-- Capacity is shared by every relationship using the same evidence at this stage.
-- A source-level journal applies to the evidence across its relationship scopes.
CREATE FUNCTION decision_evidence_closed(target_relationship bigint, target_evidence bigint)
RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT EXISTS (
  SELECT 1 FROM evidence e
  JOIN relationship related ON e.account_id IN (related.left_id,related.right_id) AND related.currency=e.currency
  JOIN close_period p ON p.relationship_id=related.id AND p.state='closed'
   AND p.date_from<=e.effective AND e.effective<p.date_to
  WHERE e.id=target_evidence AND (target_relationship IS NULL OR related.kind=(
   SELECT kind FROM relationship WHERE id=target_relationship)))
$$;

-- A relationship journal reviews only its own relationship's exception. A
-- source-level finding applies to every close that includes this evidence.
CREATE FUNCTION journal_evidence_closed(target_relationship bigint, target_evidence bigint)
RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT EXISTS (
  SELECT 1 FROM evidence e
  JOIN relationship r ON e.account_id IN (r.left_id,r.right_id) AND e.currency=r.currency
  JOIN close_period p ON p.relationship_id=r.id AND p.state='closed'
   AND p.date_from<=e.effective AND e.effective<p.date_to
  WHERE e.id=target_evidence AND (target_relationship IS NULL OR r.id=target_relationship))
$$;

CREATE FUNCTION enforce_decision_period() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_TABLE_NAME='allocation' THEN
  IF decision_evidence_closed(NEW.relationship_id, NEW.evidence_id) THEN
   RAISE EXCEPTION 'allocation affects a closed period' USING ERRCODE='23514';
  END IF;
 ELSIF TG_TABLE_NAME='match_reversal' THEN
  IF EXISTS (SELECT 1 FROM allocation a WHERE a.match_id=NEW.match_id
     AND decision_evidence_closed(a.relationship_id,a.evidence_id)) THEN
   RAISE EXCEPTION 'reversal affects a closed period' USING ERRCODE='23514';
  END IF;
 ELSE
  IF NOT EXISTS (
   SELECT 1 FROM proposal p WHERE p.id=NEW.proposal_id AND
    ((NEW.reversal_of IS NULL AND p.kind='journal'
      AND NEW.currency=p.details->>'Currency' AND NEW.debit=p.details->>'Debit' AND NEW.credit=p.details->>'Credit'
      AND (NOT (p.details ? 'JournalUnits') OR NEW.units::text=p.details->>'JournalUnits'))
     OR (NEW.reversal_of IS NOT NULL AND p.kind='journal_reversal' AND NEW.reversal_of::text=p.details->>'OriginalID'))
  ) THEN
   RAISE EXCEPTION 'journal differs from checked proposal' USING ERRCODE='23514';
  END IF;
  IF EXISTS (SELECT 1 FROM proposal p JOIN exception x ON x.id=p.exception_id
     WHERE p.id=CASE WHEN NEW.reversal_of IS NULL THEN NEW.proposal_id
                     ELSE (SELECT proposal_id FROM journal WHERE id=NEW.reversal_of) END
      AND journal_evidence_closed(x.relationship_id,x.evidence_id)) THEN
   RAISE EXCEPTION 'journal affects a closed period' USING ERRCODE='23514';
  END IF;
 END IF;
 RETURN NEW;
END
$$;

CREATE TRIGGER allocation_closed_stage BEFORE INSERT ON allocation FOR EACH ROW EXECUTE FUNCTION enforce_decision_period();
CREATE TRIGGER reversal_closed_stage BEFORE INSERT ON match_reversal FOR EACH ROW EXECUTE FUNCTION enforce_decision_period();
CREATE TRIGGER journal_closed_stage BEFORE INSERT ON journal FOR EACH ROW EXECUTE FUNCTION enforce_decision_period();

-- A fee difference and the remaining principal are separate exposures.
CREATE OR REPLACE FUNCTION close_unallocated(target_relationship bigint, date_start timestamptz, date_end timestamptz)
RETURNS TABLE (evidence_id bigint, currency text, side text, units numeric, review_entry_id bigint)
LANGUAGE sql STABLE AS $$
WITH scope AS (
 SELECT e.id,e.currency,r.kind,
  CASE WHEN e.account_id<>r.left_id OR (r.kind='activity_payout' AND e.category='payout_initiated') THEN 'right' ELSE 'left' END side,
  CASE
   WHEN r.kind='ledger_activity' AND e.account_id=r.left_id AND e.category='ledger_posting'
    AND ((account.source_ref='' AND e.reference<>'') OR (account.source_ref<>'' AND e.body->>'LedgerAccount'=account.source_ref)) THEN e.net
   WHEN r.kind='ledger_activity' AND e.account_id=r.right_id AND e.category IN ('charge_captured','refund_issued','refund_reversed') THEN e.gross
   WHEN r.kind='activity_payout' AND (e.category NOT IN ('payout_initiated','payout_failed','payout_reversed') OR
    (e.category='payout_initiated' AND e.net>0)) THEN e.net
   WHEN r.kind='payout_bank' AND e.account_id=r.left_id AND e.category='payout_initiated' AND e.net>0 THEN e.net
   WHEN r.kind='payout_bank' AND e.account_id=r.right_id AND e.category IN ('bank_credit','bank_debit','bank_fee') THEN e.net
   ELSE 0
  END capacity
 FROM relationship r JOIN account ON account.id=r.left_id
 JOIN evidence e ON e.account_id IN (r.left_id,r.right_id) AND e.currency=r.currency
 WHERE r.id=target_relationship AND NOT e.quarantined AND e.effective>=date_start AND e.effective<date_end
), remaining AS (
 SELECT s.id,s.currency,s.side,s.capacity::numeric-coalesce(allocated.units,0) units
 FROM scope s LEFT JOIN LATERAL (
  SELECT sum(a.units) units FROM allocation a JOIN relationship r ON r.id=a.relationship_id AND r.kind=s.kind
  WHERE a.evidence_id=s.id AND NOT EXISTS (SELECT 1 FROM match_reversal v WHERE v.match_id=a.match_id)
 ) allocated ON true
 WHERE s.capacity<>0
)
SELECT b.id,b.currency,b.side,b.units,review.id
FROM remaining b LEFT JOIN LATERAL (
 SELECT j.id FROM exception x JOIN proposal p ON p.exception_id=x.id AND p.relationship_id=target_relationship AND p.kind='journal'
 JOIN approval a ON a.proposal_id=p.id AND a.approved JOIN journal j ON j.proposal_id=p.id
 WHERE x.relationship_id=target_relationship AND x.evidence_id=b.id AND x.status='resolved' AND x.kind<>'fee_variance'
  AND j.currency=b.currency AND j.units::numeric=abs(b.units) AND j.reversal_of IS NULL
  AND NOT EXISTS (SELECT 1 FROM journal v WHERE v.reversal_of=j.id)
 ORDER BY j.id DESC LIMIT 1
) review ON true
WHERE b.units<>0
$$;
