-- Older imports could accept a journal whose raw rows balanced but whose
-- unique, admitted postings did not. Freeze the observed signed difference
-- and the last legacy member without changing any posting or close snapshot.
CREATE TABLE historical_ledger_imbalance (
 account_id bigint NOT NULL REFERENCES account,
 currency text NOT NULL,
 journal text NOT NULL,
 net_units numeric NOT NULL CHECK (net_units <> 0),
 last_evidence_id bigint NOT NULL REFERENCES evidence,
 PRIMARY KEY (account_id,currency,journal)
);

INSERT INTO historical_ledger_imbalance(account_id,currency,journal,net_units,last_evidence_id)
 SELECT account_id,currency,body->>'Journal',sum(net),max(id)
 FROM evidence
 WHERE source_namespace='ledger' AND category='ledger_posting' AND NOT quarantined
 GROUP BY account_id,currency,body->>'Journal'
 HAVING sum(net)<>0;

CREATE TRIGGER immutable BEFORE INSERT OR UPDATE OR DELETE OR TRUNCATE ON historical_ledger_imbalance
 FOR EACH STATEMENT EXECUTE FUNCTION refuse_change();
