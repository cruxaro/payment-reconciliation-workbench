-- A repeated posting can belong to a new source file without creating a
-- second financial event. Keep these links separate from authoritative rows.
CREATE TABLE import_repeat (
 import_id bigint NOT NULL REFERENCES import_batch,
 evidence_id bigint NOT NULL REFERENCES evidence,
 PRIMARY KEY(import_id,evidence_id)
);
CREATE INDEX import_repeat_evidence ON import_repeat(evidence_id,import_id);
CREATE TRIGGER immutable BEFORE UPDATE OR DELETE OR TRUNCATE ON import_repeat
 FOR EACH STATEMENT EXECUTE FUNCTION refuse_change();

CREATE TABLE stripe_report_control (
 id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
 import_id bigint NOT NULL REFERENCES import_batch,
 summary_digest text NOT NULL CHECK (summary_digest ~ '^[a-f0-9]{64}$'),
 date_from date NOT NULL,
 date_to date NOT NULL CHECK (date_to>date_from),
 audit_seq bigint NOT NULL REFERENCES audit_event,
 result jsonb NOT NULL CHECK (result->>'Status'='verified'),
 UNIQUE(import_id,summary_digest,date_from,date_to)
);
CREATE TRIGGER immutable BEFORE UPDATE OR DELETE OR TRUNCATE ON stripe_report_control
 FOR EACH STATEMENT EXECUTE FUNCTION refuse_change();

-- Credential-bearing requests in older versions used the generic request
-- fingerprint. Preserve the response and identity of the operation. This
-- digest must no longer be retained as a second password verifier.
UPDATE idempotency SET fingerprint=''::bytea WHERE route='/api/v1/users';

-- Earlier releases discarded the identities of re-exported rows. Preserve
-- uncertainty, since assigning a historical control failure to one guessed
-- period could permit an incorrect close.
CREATE TABLE historical_import_scope (
 import_id bigint PRIMARY KEY REFERENCES import_batch
);
INSERT INTO historical_import_scope
 SELECT id FROM import_batch WHERE coalesce((result->>'ExactDuplicates')::int,0)>0;
CREATE TRIGGER immutable BEFORE UPDATE OR DELETE OR TRUNCATE ON historical_import_scope
 FOR EACH STATEMENT EXECUTE FUNCTION refuse_change();
