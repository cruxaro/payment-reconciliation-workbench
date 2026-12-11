CREATE TABLE organization (
  id bigint PRIMARY KEY CHECK (id = 1),
  name text NOT NULL CHECK (name <> '')
);
CREATE TABLE app_user (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  username text NOT NULL UNIQUE,
  password_hash text NOT NULL,
  role text NOT NULL CHECK (role IN ('administrator','operator','approver','viewer')),
  active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE login_session (
  token_hash bytea PRIMARY KEY CHECK (octet_length(token_hash) = 32),
  user_id bigint NOT NULL REFERENCES app_user,
  csrf text NOT NULL,
  expires_at timestamptz NOT NULL
);
CREATE INDEX login_expiry ON login_session(expires_at);
CREATE TABLE entity (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  label text NOT NULL UNIQUE
);
CREATE TABLE account (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  entity_id bigint NOT NULL REFERENCES entity,
  kind text NOT NULL CHECK (kind IN ('ledger','processor','bank')),
  label text NOT NULL,
  source_ref text NOT NULL DEFAULT '',
  UNIQUE(entity_id,kind,label),
  UNIQUE(id,entity_id)
);
CREATE TABLE relationship (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  entity_id bigint NOT NULL REFERENCES entity,
  label text NOT NULL,
  kind text NOT NULL CHECK (kind IN ('ledger_activity','activity_payout','payout_bank')),
  currency text NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
  left_id bigint NOT NULL,
  right_id bigint NOT NULL,
  FOREIGN KEY (left_id,entity_id) REFERENCES account(id,entity_id),
  FOREIGN KEY (right_id,entity_id) REFERENCES account(id,entity_id),
  CHECK ((left_id = right_id) = (kind = 'activity_payout')),
  UNIQUE(kind,currency,left_id,right_id)
);
CREATE TABLE rule (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  relationship_id bigint NOT NULL REFERENCES relationship,
  window_days int NOT NULL CHECK (window_days BETWEEN 0 AND 60),
  max_pool int NOT NULL CHECK (max_pool BETWEEN 2 AND 60),
  max_subset int NOT NULL CHECK (max_subset BETWEEN 2 AND 8),
  budget int NOT NULL CHECK (budget BETWEEN 10 AND 200000),
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE(id,relationship_id)
);
CREATE TABLE audit_event (
  seq bigint PRIMARY KEY CHECK (seq > 0),
  occurred_at timestamptz NOT NULL,
  actor bigint REFERENCES app_user,
  action text NOT NULL,
  payload bytea NOT NULL,
  previous bytea NOT NULL CHECK (octet_length(previous) = 32),
  hash bytea NOT NULL UNIQUE CHECK (octet_length(hash) = 32)
);
CREATE TABLE audit_cursor (
  singleton boolean PRIMARY KEY CHECK (singleton),
  seq bigint NOT NULL,
  head bytea NOT NULL CHECK (octet_length(head) = 32)
);
INSERT INTO audit_cursor VALUES (true, 0, decode(repeat('00',32),'hex'));

CREATE TABLE import_preview (
  token text PRIMARY KEY,
  user_id bigint NOT NULL REFERENCES app_user,
  account_id bigint NOT NULL REFERENCES account,
  format text NOT NULL,
  digest text NOT NULL CHECK (digest ~ '^[a-f0-9]{64}$'),
  report jsonb NOT NULL,
  rows jsonb NOT NULL,
  expires_at timestamptz NOT NULL
);
CREATE INDEX preview_expiry ON import_preview(expires_at);
CREATE TABLE mapping_profile (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  account_id bigint NOT NULL REFERENCES account,
  label text NOT NULL,
  options jsonb NOT NULL,
  UNIQUE(account_id,label)
);
CREATE TABLE import_batch (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  account_id bigint NOT NULL REFERENCES account,
  user_id bigint NOT NULL REFERENCES app_user,
  format text NOT NULL,
  digest text NOT NULL CHECK (digest ~ '^[a-f0-9]{64}$'),
  created_at timestamptz NOT NULL DEFAULT now(),
  audit_seq bigint NOT NULL REFERENCES audit_event,
  result jsonb NOT NULL,
  UNIQUE(account_id,digest)
);
CREATE TABLE evidence (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  account_id bigint NOT NULL REFERENCES account,
  import_id bigint NOT NULL REFERENCES import_batch,
  audit_seq bigint NOT NULL REFERENCES audit_event,
  row_number int NOT NULL CHECK (row_number > 0),
  source_namespace text NOT NULL,
  source_id text NOT NULL,
  reference text NOT NULL,
  related text NOT NULL,
  payout text NOT NULL,
  currency text NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
  category text NOT NULL,
  effective timestamptz NOT NULL,
  ingested timestamptz NOT NULL DEFAULT now(),
  gross bigint NOT NULL,
  net bigint NOT NULL,
  quarantined boolean NOT NULL,
  fingerprint text NOT NULL CHECK (fingerprint ~ '^[a-f0-9]{64}$'),
  body jsonb NOT NULL,
  UNIQUE (import_id,row_number)
);
CREATE UNIQUE INDEX evidence_identity ON evidence(account_id,source_namespace,source_id) WHERE source_id <> '' AND NOT quarantined;
CREATE INDEX evidence_scope ON evidence(account_id,currency,effective,id);
CREATE INDEX evidence_payout ON evidence(account_id,currency,payout) WHERE payout <> '';
CREATE INDEX evidence_ref ON evidence(account_id,reference) WHERE reference <> '';

CREATE TABLE job (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  relationship_id bigint NOT NULL REFERENCES relationship,
  rule_id bigint NOT NULL,
  FOREIGN KEY (rule_id,relationship_id) REFERENCES rule(id,relationship_id),
  requester bigint NOT NULL REFERENCES app_user,
  created_at timestamptz NOT NULL DEFAULT now(),
  cutoff bigint NOT NULL REFERENCES audit_event,
  date_from timestamptz NOT NULL,
  date_to timestamptz NOT NULL CHECK (date_to > date_from),
  state text NOT NULL DEFAULT 'queued' CHECK (state IN ('queued','running','succeeded','failed','cancelled')),
  attempt int NOT NULL DEFAULT 0 CHECK (attempt BETWEEN 0 AND 4),
  available_at timestamptz NOT NULL DEFAULT now(),
  lease_until timestamptz,
  cancelled boolean NOT NULL DEFAULT false,
  progress int NOT NULL DEFAULT 0 CHECK (progress BETWEEN 0 AND 100),
  result jsonb NOT NULL DEFAULT '{}',
  error text NOT NULL DEFAULT ''
);
CREATE INDEX job_claim ON job(available_at,id) WHERE state IN ('queued','running');
CREATE TABLE match_group (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  relationship_id bigint NOT NULL REFERENCES relationship,
  job_id bigint REFERENCES job,
  audit_seq bigint NOT NULL REFERENCES audit_event,
  trace jsonb NOT NULL,
  UNIQUE(id,relationship_id)
);
CREATE TABLE allocation (
  match_id bigint NOT NULL,
  relationship_id bigint NOT NULL,
  evidence_id bigint NOT NULL REFERENCES evidence,
  side text NOT NULL CHECK (side IN ('left','right')),
  units bigint NOT NULL CHECK (units <> 0),
  FOREIGN KEY (match_id,relationship_id) REFERENCES match_group(id,relationship_id),
  PRIMARY KEY(match_id,evidence_id)
);
CREATE INDEX allocation_evidence ON allocation(evidence_id,relationship_id,match_id);
CREATE TABLE match_reversal (
  match_id bigint PRIMARY KEY REFERENCES match_group,
  audit_seq bigint NOT NULL REFERENCES audit_event,
  rationale text NOT NULL CHECK (rationale <> '')
);

CREATE TABLE exception (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  scope_key text NOT NULL UNIQUE,
  relationship_id bigint REFERENCES relationship,
  evidence_id bigint REFERENCES evidence,
  import_id bigint REFERENCES import_batch,
  kind text NOT NULL,
  severity text NOT NULL CHECK (severity IN ('info','warning','error')),
  status text NOT NULL DEFAULT 'open' CHECK (status IN ('open','investigating','pending_approval','resolved')),
  owner_id bigint REFERENCES app_user,
  detail jsonb NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX exception_open ON exception(relationship_id,id) WHERE status <> 'resolved';
CREATE TABLE exception_note (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  exception_id bigint NOT NULL REFERENCES exception,
  audit_seq bigint NOT NULL REFERENCES audit_event,
  note text NOT NULL CHECK (note <> '')
);
CREATE TABLE fee_schedule (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  account_id bigint NOT NULL REFERENCES account,
  currency text NOT NULL,
  category text NOT NULL,
  effective_from timestamptz NOT NULL,
  terms jsonb NOT NULL,
  audit_seq bigint NOT NULL REFERENCES audit_event,
  UNIQUE(account_id,currency,category,effective_from)
);
CREATE TABLE proposal (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  kind text NOT NULL CHECK (kind IN ('journal','journal_reversal','manual_match','match_reversal','reopen')),
  exception_id bigint REFERENCES exception,
  relationship_id bigint REFERENCES relationship,
  maker bigint NOT NULL REFERENCES app_user,
  audit_seq bigint NOT NULL REFERENCES audit_event,
  rationale text NOT NULL CHECK (rationale <> ''),
  details jsonb NOT NULL,
  UNIQUE(id,maker)
);
CREATE TABLE approval (
  proposal_id bigint PRIMARY KEY,
  maker bigint NOT NULL,
  checker bigint NOT NULL REFERENCES app_user CHECK (checker <> maker),
  FOREIGN KEY (proposal_id,maker) REFERENCES proposal(id,maker),
  approved boolean NOT NULL,
  rationale text NOT NULL CHECK (rationale <> ''),
  audit_seq bigint NOT NULL REFERENCES audit_event
);
CREATE TABLE journal (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  proposal_id bigint NOT NULL UNIQUE REFERENCES approval(proposal_id),
  audit_seq bigint NOT NULL REFERENCES audit_event,
  currency text NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
  debit text NOT NULL,
  credit text NOT NULL CHECK (debit <> credit),
  units bigint NOT NULL CHECK (units > 0),
  reversal_of bigint UNIQUE REFERENCES journal
);
CREATE TABLE close_period (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  relationship_id bigint NOT NULL REFERENCES relationship,
  date_from timestamptz NOT NULL,
  date_to timestamptz NOT NULL CHECK (date_to > date_from),
  state text NOT NULL DEFAULT 'open' CHECK (state IN ('open','prepared','closed')),
  UNIQUE(relationship_id,date_from,date_to)
);
CREATE TABLE close_snapshot (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  period_id bigint NOT NULL REFERENCES close_period,
  cutoff bigint NOT NULL REFERENCES audit_event,
  audit_seq bigint NOT NULL REFERENCES audit_event,
  body jsonb NOT NULL
);
CREATE TABLE idempotency (
  actor bigint NOT NULL REFERENCES app_user,
  route text NOT NULL,
  key text NOT NULL,
  fingerprint bytea NOT NULL,
  response jsonb NOT NULL,
  PRIMARY KEY(actor,route,key)
);

CREATE FUNCTION refuse_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 RAISE EXCEPTION 'authoritative records are immutable' USING ERRCODE = '55000';
END
$$;
DO $$
DECLARE relation text;
BEGIN
 FOREACH relation IN ARRAY ARRAY['import_batch','evidence','rule','audit_event','match_group','allocation','match_reversal','approval','journal','proposal','exception_note','fee_schedule','close_snapshot'] LOOP
  EXECUTE format('CREATE TRIGGER immutable BEFORE UPDATE OR DELETE OR TRUNCATE ON %I FOR EACH STATEMENT EXECUTE FUNCTION refuse_change()', relation);
 END LOOP;
END
$$;

CREATE FUNCTION enforce_relationship() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE l text; r text;
BEGIN
 SELECT kind INTO l FROM account WHERE id=NEW.left_id;
 SELECT kind INTO r FROM account WHERE id=NEW.right_id;
 IF NOT ((NEW.kind='ledger_activity' AND l='ledger' AND r='processor')
  OR (NEW.kind='activity_payout' AND l='processor' AND r='processor')
  OR (NEW.kind='payout_bank' AND l='processor' AND r='bank')) THEN
  RAISE EXCEPTION 'invalid relationship accounts' USING ERRCODE = '23514';
 END IF;
 RETURN NEW;
END
$$;
CREATE TRIGGER relationship_accounts BEFORE INSERT ON relationship FOR EACH ROW EXECUTE FUNCTION enforce_relationship();

CREATE FUNCTION check_allocation() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE ev evidence; rel relationship; capacity bigint; allocated numeric;
BEGIN
 SELECT * INTO rel FROM relationship WHERE id=NEW.relationship_id;
 -- Updating the guard row fences transactions even under snapshot isolation.
 UPDATE allocation_guard SET revision=revision+1 WHERE relationship_id=NEW.relationship_id AND evidence_id=NEW.evidence_id;
 IF NOT FOUND THEN
  INSERT INTO allocation_guard(relationship_id,evidence_id,revision) VALUES(NEW.relationship_id,NEW.evidence_id,1)
    ON CONFLICT (relationship_id,evidence_id) DO UPDATE SET revision=allocation_guard.revision+1;
 END IF;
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
 SELECT COALESCE(SUM(abs(a.units::numeric)),0) INTO allocated FROM allocation a
 WHERE a.relationship_id=rel.id AND a.evidence_id=ev.id
  AND NOT EXISTS (SELECT 1 FROM match_reversal r WHERE r.match_id=a.match_id);
 IF capacity=0 OR sign(capacity)<>sign(NEW.units) OR allocated+abs(NEW.units::numeric)>abs(capacity::numeric) THEN
  RAISE EXCEPTION 'allocation exceeds signed remaining capacity' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END
$$;
CREATE TABLE allocation_guard (
 relationship_id bigint NOT NULL REFERENCES relationship,
 evidence_id bigint NOT NULL REFERENCES evidence,
 revision bigint NOT NULL,
 PRIMARY KEY(relationship_id,evidence_id)
);
CREATE TRIGGER allocation_capacity BEFORE INSERT ON allocation FOR EACH ROW EXECUTE FUNCTION check_allocation();

CREATE FUNCTION check_match() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE match bigint; l numeric; r numeric;
BEGIN
 IF TG_TABLE_NAME='match_group' THEN match:=NEW.id; ELSE match:=NEW.match_id; END IF;
 SELECT sum(units) FILTER (WHERE side='left'),sum(units) FILTER (WHERE side='right') INTO l,r FROM allocation WHERE match_id=match;
 IF l IS NULL OR r IS NULL OR l<>r THEN
  RAISE EXCEPTION 'match must conserve signed amounts on both sides' USING ERRCODE='23514';
 END IF;
 RETURN NULL;
END
$$;
CREATE CONSTRAINT TRIGGER match_balance AFTER INSERT ON match_group DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION check_match();
CREATE CONSTRAINT TRIGGER allocation_balance AFTER INSERT ON allocation DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION check_match();

CREATE FUNCTION journal_approval() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE allowed boolean; original journal;
BEGIN
 SELECT approved INTO allowed FROM approval WHERE proposal_id=NEW.proposal_id;
 IF allowed IS DISTINCT FROM true THEN RAISE EXCEPTION 'journal requires approval' USING ERRCODE='23514'; END IF;
 IF NEW.reversal_of IS NOT NULL THEN
  SELECT * INTO original FROM journal WHERE id=NEW.reversal_of;
  IF original.reversal_of IS NOT NULL OR original.debit<>NEW.credit OR original.credit<>NEW.debit
   OR original.currency<>NEW.currency OR original.units<>NEW.units THEN
   RAISE EXCEPTION 'invalid compensating entry' USING ERRCODE='23514';
  END IF;
 END IF;
 RETURN NEW;
END
$$;
CREATE TRIGGER journal_requires_approval BEFORE INSERT ON journal FOR EACH ROW EXECUTE FUNCTION journal_approval();
