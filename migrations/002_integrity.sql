CREATE FUNCTION validate_allocation_context() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE ev evidence; rel relationship; account_ref text;
BEGIN
 SELECT * INTO ev FROM evidence WHERE id=NEW.evidence_id;
 SELECT * INTO rel FROM relationship WHERE id=NEW.relationship_id;
 IF EXISTS(SELECT 1 FROM close_period p WHERE p.relationship_id=NEW.relationship_id AND p.state='closed'
  AND ev.effective>=p.date_from AND ev.effective<p.date_to) THEN
  RAISE EXCEPTION 'allocation affects a closed period' USING ERRCODE='23514';
 END IF;
 IF rel.kind='ledger_activity' AND NEW.side='left' THEN
  SELECT source_ref INTO account_ref FROM account WHERE id=rel.left_id;
  IF (account_ref='' AND ev.reference='') OR (account_ref<>'' AND ev.body->>'LedgerAccount' IS DISTINCT FROM account_ref) THEN
   RAISE EXCEPTION 'ledger posting is outside the reconciliation account' USING ERRCODE='23514';
  END IF;
 END IF;
 RETURN NEW;
END
$$;
CREATE TRIGGER allocation_context BEFORE INSERT ON allocation FOR EACH ROW EXECUTE FUNCTION validate_allocation_context();

CREATE FUNCTION validate_checker() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NOT EXISTS (SELECT 1 FROM app_user WHERE id=NEW.checker AND active AND role='approver') THEN
  RAISE EXCEPTION 'decision requires an active approver' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END
$$;
CREATE TRIGGER approval_checker BEFORE INSERT ON approval FOR EACH ROW EXECUTE FUNCTION validate_checker();

CREATE TABLE run_finding (
 job_id bigint NOT NULL REFERENCES job,
 audit_seq bigint NOT NULL REFERENCES audit_event,
 evidence_id bigint NOT NULL REFERENCES evidence,
 kind text NOT NULL,
 severity text NOT NULL CHECK (severity IN ('info','warning','error')),
 detail jsonb NOT NULL,
 PRIMARY KEY(job_id,evidence_id,kind)
);
CREATE TRIGGER immutable BEFORE UPDATE OR DELETE OR TRUNCATE ON run_finding FOR EACH STATEMENT EXECUTE FUNCTION refuse_change();
