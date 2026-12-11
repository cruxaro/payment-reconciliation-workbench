package storage

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"

	"github.com/jackc/pgx/v5"

	"github.com/orivstelq/payment-reconciliation-workbench/internal/audit"
)

func canonicalDigest(raw json.RawMessage) (string, error) { return audit.DigestJSON(raw) }
func verifyAudit(events []audit.Event, head audit.Checkpoint) error {
	return audit.Verify(events, head)
}

func collectClose(ctx context.Context, q Queryer, id int64, input RunInput) (json.RawMessage, error) {
	var result json.RawMessage
	err := q.QueryRow(ctx, `WITH r AS (SELECT * FROM relationship WHERE id=$1),
  e AS (SELECT e.* FROM evidence e,r WHERE e.account_id IN(r.left_id,r.right_id) AND e.currency=r.currency AND e.effective>=$2 AND e.effective<$3
    AND (r.kind<>'ledger_activity' OR e.category NOT IN ('payout_failed','payout_reversed'))),
  g AS (SELECT m.id,m.relationship_id,m.job_id,m.audit_seq,m.trace FROM match_group m JOIN relationship owner ON owner.id=m.relationship_id JOIN r ON owner.kind=r.kind WHERE EXISTS(SELECT 1 FROM allocation a JOIN e ON e.id=a.evidence_id WHERE a.match_id=m.id)),
  e2 AS (SELECT * FROM evidence f WHERE id IN(SELECT id FROM e) OR id IN(SELECT a.evidence_id FROM allocation a WHERE a.match_id IN(SELECT id FROM g))
    OR (EXISTS (SELECT 1 FROM r WHERE r.kind<>'ledger_activity') AND f.payout<>'' AND f.category IN ('payout_failed','payout_reversed') AND NOT f.quarantined AND EXISTS (
      SELECT 1 FROM e WHERE e.account_id=f.account_id AND e.currency=f.currency AND e.payout=f.payout))),
  sources AS (SELECT import_id FROM e2 UNION SELECT i.import_id FROM import_repeat i JOIN e2 ON e2.id=i.evidence_id
   UNION SELECT h.import_id FROM historical_import_scope h JOIN import_batch old ON old.id=h.import_id,r WHERE old.account_id IN(r.left_id,r.right_id)),
  x AS (SELECT * FROM exception WHERE (evidence_id IN (SELECT id FROM e) AND (relationship_id=$1 OR relationship_id IS NULL))
    OR (evidence_id IS NULL AND relationship_id IS NULL AND import_id IN(SELECT import_id FROM sources))),
  p AS (SELECT p.* FROM proposal p WHERE p.relationship_id=$1 OR p.exception_id IN (SELECT id FROM x)),
  document AS MATERIALIZED (
 SELECT jsonb_build_object('period',$4::bigint,'relationship',$1::bigint,'cutoff',$5::bigint,'from',$2::timestamptz,'to',$3::timestamptz,
  'imports',(SELECT coalesce(jsonb_agg(jsonb_strip_nulls(to_jsonb(v)) ORDER BY v.id),'[]') FROM (
    SELECT id,account_id,format,digest,audit_seq,result#>'{Report,BalanceChecks}' balance_checks,result#>'{Report,NormalizationVersion}' normalization_version,result#>'{Report,ProfileSHA256}' profile_sha256
    FROM import_batch WHERE id IN(SELECT import_id FROM sources)) v),
  'report_controls',(SELECT coalesce(jsonb_agg(c ORDER BY c.id),'[]') FROM stripe_report_control c WHERE c.import_id IN(SELECT import_id FROM sources)),
  'repeat_membership',(SELECT coalesce(jsonb_agg(i ORDER BY i.import_id,i.evidence_id),'[]') FROM import_repeat i WHERE i.evidence_id IN(SELECT id FROM e2)),
  'rules',(SELECT coalesce(jsonb_agg(v ORDER BY v.id),'[]') FROM rule v WHERE relationship_id=$1),
  'runs',(SELECT coalesce(jsonb_agg(v ORDER BY v.id),'[]') FROM (SELECT id,rule_id,date_from,date_to,cutoff,state,result FROM job WHERE relationship_id=$1 AND date_from<=$2 AND date_to>=$3) v),
  'matches',(SELECT coalesce(jsonb_agg(g ORDER BY g.id),'[]') FROM g),
  'allocations',(SELECT coalesce(jsonb_agg(v ORDER BY v.match_id,v.evidence_id),'[]') FROM (SELECT a.match_id,a.evidence_id,a.side,a.units::text
    FROM allocation a WHERE a.match_id IN(SELECT id FROM g)) v),
  'unallocated_evidence',(SELECT coalesce(jsonb_agg(v ORDER BY v.evidence_id),'[]') FROM (
    SELECT evidence_id,currency,side,units::text,review_entry_id FROM close_unallocated($1,$2,$3)) v),
  'evidence',(SELECT coalesce(jsonb_agg(v ORDER BY v.id),'[]') FROM (SELECT id,import_id,account_id,category,currency,net::text,source_id,audit_seq FROM e2) v),
  'exceptions',(SELECT coalesce(jsonb_agg(x ORDER BY x.id),'[]') FROM x),
  'approvals',(SELECT coalesce(jsonb_agg(v ORDER BY v.proposal_id),'[]') FROM approval v JOIN p ON p.id=v.proposal_id),
  'journal',(SELECT coalesce(jsonb_agg(v ORDER BY v.id),'[]') FROM (SELECT j.id,j.proposal_id,j.debit,j.credit,j.currency,j.units::text,j.reversal_of
   FROM journal j JOIN p ON p.id=j.proposal_id) v),
  'reversals',(SELECT coalesce(jsonb_agg(v ORDER BY v.match_id),'[]') FROM match_reversal v JOIN g ON g.id=v.match_id)
 ) AS body)
 SELECT body FROM document WHERE octet_length(body::text)<$6`, input.RelationshipID, input.From, input.To, id, input.Cutoff, audit.MaxBundle).Scan(&result)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, audit.ErrBundleLimit
	}
	return result, err
}

func writeEvidenceBundle(ctx context.Context, q Queryer, w io.Writer, snapshot []byte, checkpoint audit.Checkpoint) error {
	if len(snapshot) >= audit.MaxBundle {
		return audit.ErrBundleLimit
	}
	events, err := readEvents(ctx, q, checkpoint.Sequence, audit.MaxBundle-len(snapshot))
	if err != nil {
		return err
	}
	return audit.Export(w, snapshot, events, checkpoint)
}

func (s *Store) EvidenceBundle(ctx context.Context, id int64) ([]byte, error) {
	var snapshot json.RawMessage
	var seq int64
	var hash []byte
	err := s.DB.QueryRow(ctx, `SELECT CASE WHEN octet_length(s.body::text)<$2 THEN s.body END,s.audit_seq,a.hash
 FROM close_snapshot s JOIN audit_event a ON a.seq=s.audit_seq WHERE s.id=$1`, id, audit.MaxBundle).Scan(&snapshot, &seq, &hash)
	if err != nil {
		return nil, err
	}
	if len(snapshot) == 0 {
		return nil, audit.ErrBundleLimit
	}
	var zip bytes.Buffer
	checkpoint := audit.Checkpoint{Sequence: seq, Hash: hex.EncodeToString(hash)}
	if err := writeEvidenceBundle(ctx, s.DB, &zip, snapshot, checkpoint); err != nil {
		return nil, err
	}
	return zip.Bytes(), nil
}
