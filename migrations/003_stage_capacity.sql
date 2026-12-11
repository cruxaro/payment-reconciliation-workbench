-- Each financial stage has its own capacity. Multiple configured account
-- pairs cannot consume the same payout or posting twice within a stage.
CREATE TABLE stage_allocation_guard (
 kind text NOT NULL CHECK (kind IN ('ledger_activity','activity_payout','payout_bank')),
 evidence_id bigint NOT NULL REFERENCES evidence,
 revision bigint NOT NULL,
 PRIMARY KEY(kind,evidence_id)
);
ALTER TABLE match_group ADD COLUMN creation_xid xid8 NOT NULL DEFAULT pg_current_xact_id();
DROP TRIGGER allocation_balance ON allocation;
CREATE INDEX allocation_stage_lookup ON allocation(evidence_id) INCLUDE(relationship_id,match_id,units);

CREATE OR REPLACE FUNCTION check_allocation() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE ev evidence; rel relationship; capacity bigint; allocated numeric;
BEGIN
 SELECT * INTO rel FROM relationship WHERE id=NEW.relationship_id;
 -- Updating the guard row fences transactions even under snapshot isolation.
 IF NOT EXISTS (SELECT 1 FROM match_group WHERE id=NEW.match_id AND creation_xid=pg_current_xact_id()) THEN
  RAISE EXCEPTION 'allocations must be inserted with their match group' USING ERRCODE='23514';
 END IF;
 INSERT INTO stage_allocation_guard(kind,evidence_id,revision) VALUES(rel.kind,NEW.evidence_id,1)
  ON CONFLICT (kind,evidence_id) DO UPDATE SET revision=stage_allocation_guard.revision+1;
 SELECT * INTO ev FROM evidence WHERE id=NEW.evidence_id;
 IF ev.quarantined OR ev.currency<>rel.currency OR ev.account_id<>(CASE NEW.side WHEN 'left' THEN rel.left_id ELSE rel.right_id END) THEN
  RAISE EXCEPTION 'allocation outside eligible scope' USING ERRCODE='23514';
 END IF;
 IF EXISTS (SELECT 1 FROM evidence f WHERE f.account_id=ev.account_id AND f.currency=ev.currency AND f.payout=ev.payout
    AND ev.payout<>'' AND f.category IN ('payout_failed','payout_reversed') AND NOT f.quarantined) THEN
  RAISE EXCEPTION 'reversed or failed payout evidence' USING ERRCODE='23514';
 END IF;
 capacity := CASE
  WHEN rel.kind='ledger_activity' AND NEW.side='left' AND ev.category='ledger_posting' THEN ev.net
  WHEN rel.kind='ledger_activity' AND NEW.side='right' AND ev.category IN ('charge_captured','refund_issued','refund_reversed') THEN ev.gross
  WHEN rel.kind='activity_payout' AND NEW.side='left' AND ev.category NOT IN ('payout_initiated','payout_failed','payout_reversed') THEN ev.net
  WHEN rel.kind='activity_payout' AND NEW.side='right' AND ev.category='payout_initiated' AND ev.net>0 THEN ev.net
  WHEN rel.kind='payout_bank' AND NEW.side='left' AND ev.category='payout_initiated' AND ev.net>0 THEN ev.net
  WHEN rel.kind='payout_bank' AND NEW.side='right' AND ev.category IN ('bank_credit','bank_debit') THEN ev.net
  ELSE 0 END;
 SELECT COALESCE(SUM(abs(a.units::numeric)),0) INTO allocated FROM allocation a JOIN relationship related ON related.id=a.relationship_id
 WHERE related.kind=rel.kind AND a.evidence_id=ev.id
  AND NOT EXISTS (SELECT 1 FROM match_reversal r WHERE r.match_id=a.match_id);
 IF capacity=0 OR sign(capacity)<>sign(NEW.units) OR allocated+abs(NEW.units::numeric)>abs(capacity::numeric) THEN
  RAISE EXCEPTION 'allocation exceeds signed remaining capacity' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END
$$;
DROP TABLE allocation_guard;
