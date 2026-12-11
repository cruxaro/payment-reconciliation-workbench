package storage

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/domain"
)

func proposeForTest(t *testing.T, s *Store, input ProposalInput) (int64, error) {
	t.Helper()
	input.Rationale = "Review of synthetic evidence"
	var proposal int64
	err := s.Write(t.Context(), func(tx pgx.Tx) error {
		var err error
		proposal, err = Propose(t.Context(), tx, 1, input)
		return err
	})
	return proposal, err
}

func decideForTest(t *testing.T, s *Store, proposal int64, approve bool) error {
	t.Helper()
	return s.Write(t.Context(), func(tx pgx.Tx) error {
		return Decide(t.Context(), tx, 2, proposal, Decision{Approve: approve, Rationale: "Independent synthetic review"})
	})
}

func requireFindingStatus(t *testing.T, s *Store, finding int64, want string) {
	t.Helper()
	var got string
	if err := s.DB.QueryRow(t.Context(), "SELECT status FROM exception WHERE id=$1", finding).Scan(&got); err != nil || got != want {
		t.Fatalf("finding status %q, want %q, error %v", got, want, err)
	}
}

func TestPostgresScopedPartialManualApproval(t *testing.T) {
	s := openTest(t)
	rel, left, right := createFixture(t, s)
	var finding int64
	err := s.DB.QueryRow(t.Context(), `INSERT INTO exception(scope_key,relationship_id,evidence_id,kind,severity,detail)
 VALUES('unmatched',$1,$2,'missing_in_bank','warning','{}') RETURNING id`, rel.ID, left).Scan(&finding)
	if err != nil {
		t.Fatal(err)
	}
	journal := ProposalInput{Kind: "journal", ExceptionID: finding, Currency: "USD", Debit: "variance", Credit: "cash", Amount: "1.00"}
	pending, err := proposeForTest(t, s, journal)
	if err != nil {
		t.Fatal(err)
	}
	match := ProposalInput{Kind: "manual_match", RelationshipID: rel.ID, Legs: []domain.Leg{
		{EvidenceID: left, Side: "left", Units: 40}, {EvidenceID: right, Side: "right", Units: 40},
	}}
	partial, err := proposeForTest(t, s, match)
	if err != nil {
		t.Fatal(err)
	}
	if err := decideForTest(t, s, partial, true); err != nil {
		t.Fatal(err)
	}
	if err := decideForTest(t, s, pending, true); !errors.Is(err, domain.ErrConflict) {
		t.Fatal("stale balance approved", err)
	}
	if err := decideForTest(t, s, pending, false); err != nil {
		t.Fatal(err)
	}

	match.ExceptionID = finding
	partial, err = proposeForTest(t, s, match)
	if err != nil {
		t.Fatal(err)
	}
	if err := decideForTest(t, s, partial, true); err != nil {
		t.Fatal(err)
	}
	requireFindingStatus(t, s, finding, "open")
	match.Legs[0].Units, match.Legs[1].Units = 20, 20
	full, err := proposeForTest(t, s, match)
	if err != nil {
		t.Fatal(err)
	}
	if err := decideForTest(t, s, full, true); err != nil {
		t.Fatal(err)
	}
	requireFindingStatus(t, s, finding, "resolved")

	var group int64
	if err := s.DB.QueryRow(t.Context(), `SELECT g.id FROM match_group g JOIN approval a ON a.audit_seq=g.audit_seq WHERE a.proposal_id=$1`, full).Scan(&group); err != nil {
		t.Fatal(err)
	}
	reverse, err := proposeForTest(t, s, ProposalInput{Kind: "match_reversal", OriginalID: group})
	if err != nil {
		t.Fatal(err)
	}
	if err := decideForTest(t, s, reverse, true); err != nil {
		t.Fatal(err)
	}
	requireFindingStatus(t, s, finding, "open")
}

func TestPostgresInvalidDecisionScope(t *testing.T) {
	s := openTest(t)
	rel, left, right := createFixture(t, s)
	executeSQL(t, s, `INSERT INTO exception(scope_key,relationship_id,evidence_id,kind,severity,detail)
 VALUES('target',1,$1,'missing_in_bank','warning','{}'),('source',NULL,NULL,'invalid_source_rows','error','{}')`, left)
	journal := ProposalInput{Kind: "journal", ExceptionID: 1, Currency: "USD", Debit: "variance", Credit: "cash", Amount: "1.00"}
	for _, change := range []func(*ProposalInput){
		func(p *ProposalInput) { p.ExceptionID = 2 }, func(p *ProposalInput) { p.Currency = "EUR" },
		func(p *ProposalInput) { p.RelationshipID = 99 }, func(p *ProposalInput) { p.OriginalID = 1 },
		func(p *ProposalInput) { p.Kind = "reopen"; p.OriginalID = 1 }, func(p *ProposalInput) { p.Amount = "1.01" },
	} {
		input := journal
		change(&input)
		if _, err := proposeForTest(t, s, input); err == nil {
			t.Fatal("accepted mismatched decision", input.Kind)
		}
	}
	// Reuse another eligible left row, leaving the disputed row out of the otherwise valid match.
	var other int64
	err := s.DB.QueryRow(t.Context(), `INSERT INTO evidence(account_id,import_id,audit_seq,row_number,source_namespace,source_id,reference,related,payout,currency,category,effective,gross,net,quarantined,fingerprint,body)
 SELECT account_id,import_id,audit_seq,2,source_namespace,'other',reference,related,payout,currency,category,effective,gross,net,false,fingerprint,body FROM evidence WHERE id=$1 RETURNING id`, left).Scan(&other)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := proposeForTest(t, s, ProposalInput{Kind: "manual_match", ExceptionID: 1, RelationshipID: rel.ID, Legs: []domain.Leg{
		{EvidenceID: other, Side: "left", Units: 100}, {EvidenceID: right, Side: "right", Units: 100},
	}}); !errors.Is(err, domain.ErrInvalid) {
		t.Fatal("unrelated legs accepted", err)
	}

	pending, err := proposeForTest(t, s, journal)
	if err != nil {
		t.Fatal(err)
	}
	executeSQL(t, s, `UPDATE exception SET detail='{"revised":true}' WHERE id=1`)
	if err := decideForTest(t, s, pending, true); !errors.Is(err, domain.ErrConflict) {
		t.Fatal("superseded trace accepted", err)
	}
	if err := decideForTest(t, s, pending, false); err != nil {
		t.Fatal(err)
	}
	requireFindingStatus(t, s, 1, "open")
}

func TestPostgresClosedSharedStageDecision(t *testing.T) {
	s := openTest(t)
	rel, left, right := createFixture(t, s)
	executeSQL(t, s, `INSERT INTO account(entity_id,kind,label) VALUES(1,'bank','Alternate bank');
 INSERT INTO relationship(entity_id,label,kind,currency,left_id,right_id) VALUES(1,'Other settlement','payout_bank','USD',1,3)`)
	legs := []domain.Leg{{EvidenceID: left, Side: "left", Units: 40}, {EvidenceID: right, Side: "right", Units: 40}}
	match, err := proposeForTest(t, s, ProposalInput{Kind: "manual_match", RelationshipID: rel.ID, Legs: legs})
	if err != nil {
		t.Fatal(err)
	}
	if err := decideForTest(t, s, match, true); err != nil {
		t.Fatal(err)
	}
	executeSQL(t, s, `INSERT INTO exception(scope_key,relationship_id,evidence_id,kind,severity,detail)
 VALUES('shortfall',1,$1,'missing_in_bank','warning','{}')`, left)
	journal, err := proposeForTest(t, s, ProposalInput{Kind: "journal", ExceptionID: 1, Currency: "USD", Debit: "variance", Credit: "cash", Amount: "0.60"})
	if err != nil {
		t.Fatal(err)
	}
	if err := decideForTest(t, s, journal, true); err != nil {
		t.Fatal(err)
	}
	var reversals []int64
	for _, kind := range []string{"match_reversal", "journal_reversal"} {
		id, err := proposeForTest(t, s, ProposalInput{Kind: kind, OriginalID: 1})
		if err != nil {
			t.Fatal(err)
		}
		reversals = append(reversals, id)
	}
	executeSQL(t, s, `INSERT INTO close_period(relationship_id,date_from,date_to,state) VALUES(2,'2026-01-01','2026-02-01','closed')`)
	if err := decideForTest(t, s, reversals[0], true); !errors.Is(err, domain.ErrConflict) {
		t.Fatal("closed shared stage match reversal", err)
	}
	err = s.Write(t.Context(), func(tx pgx.Tx) error {
		seq, err := Append(t.Context(), tx, 1, "fixture.manual", map[string]any{})
		if err != nil {
			return err
		}
		_, err = commitMatch(t.Context(), tx, rel.ID, 0, seq, domain.Match{Legs: legs})
		return err
	})
	if err == nil {
		t.Fatal("database allowed a fresh allocation against closed shared evidence")
	}
	if _, err := s.DB.Exec(t.Context(), `INSERT INTO match_reversal VALUES(1,1,'synthetic check')`); err == nil {
		t.Fatal("database allowed reversal against closed shared evidence")
	}
	// The journal is relationship-specific. Closing the other relationship does
	// not depend on this variance. Its own close does.
	executeSQL(t, s, `INSERT INTO close_period(relationship_id,date_from,date_to,state) VALUES(1,'2026-01-01','2026-02-01','closed')`)
	if err := decideForTest(t, s, reversals[1], true); !errors.Is(err, domain.ErrConflict) {
		t.Fatal("closed journal reversal", err)
	}

}

func TestPostgresFeeJournalSeparateFromPrincipal(t *testing.T) {
	s := openTest(t)
	createFixture(t, s)
	executeSQL(t, s, `INSERT INTO account(entity_id,kind,label,source_ref) VALUES(1,'ledger','Ledger','clearing');
 INSERT INTO relationship(entity_id,label,kind,currency,left_id,right_id) VALUES(1,'Charges','ledger_activity','USD',3,1);
 INSERT INTO fee_schedule(account_id,currency,category,effective_from,terms,audit_seq)
 VALUES(1,'USD','charge_captured','2026-01-01','{}',1);
 INSERT INTO evidence(account_id,import_id,audit_seq,row_number,source_namespace,source_id,reference,related,payout,currency,category,effective,gross,net,quarantined,fingerprint,body)
 VALUES(1,1,1,2,'fixture','charge','reference','','','USD','charge_captured','2026-01-02',10,5,false,repeat('c',64),'{}');
 INSERT INTO exception(scope_key,relationship_id,evidence_id,kind,severity,detail) VALUES
 ('fee-minus',2,3,'fee_variance','warning','{"FeeScheduleID":1,"LeftAmount":"-5","RightAmount":"5"}'),
 ('principal',2,3,'missing_in_ledger','warning','{}')`)
	input := ProposalInput{Kind: "journal", ExceptionID: 1, Currency: "USD", Debit: "fees", Credit: "processor", Amount: "0.10"}
	fee, err := proposeForTest(t, s, input)
	if err != nil {
		t.Fatal(err)
	}
	if err := decideForTest(t, s, fee, true); err != nil {
		t.Fatal(err)
	}
	var reviewed bool
	if err := s.DB.QueryRow(t.Context(), `SELECT review_entry_id IS NOT NULL FROM close_unallocated(2,'2026-01-01','2026-01-03') WHERE evidence_id=3`).Scan(&reviewed); err != nil || reviewed {
		t.Fatal("fee adjustment reviewed principal", reviewed, err)
	}
	input.ExceptionID = 2
	principal, err := proposeForTest(t, s, input)
	if err != nil {
		t.Fatal(err)
	}
	if err := decideForTest(t, s, principal, true); err != nil {
		t.Fatal(err)
	}
	if err := s.DB.QueryRow(t.Context(), `SELECT review_entry_id IS NOT NULL FROM close_unallocated(2,'2026-01-01','2026-01-03') WHERE evidence_id=3`).Scan(&reviewed); err != nil || !reviewed {
		t.Fatal("missing independent principal adjustment", reviewed, err)
	}
}
