-- Recompute eligible capacity from authoritative rows and active allocations.
-- A resolved exception alone is not evidence that its remaining units were reviewed.
CREATE FUNCTION close_unallocated(target_relationship bigint, date_start timestamptz, date_end timestamptz)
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
 WHERE x.relationship_id=target_relationship AND x.evidence_id=b.id AND x.status='resolved'
  AND j.currency=b.currency AND j.units::numeric=abs(b.units) AND j.reversal_of IS NULL
  AND NOT EXISTS (SELECT 1 FROM journal v WHERE v.reversal_of=j.id)
 ORDER BY j.id DESC LIMIT 1
) review ON true
WHERE b.units<>0
$$;
