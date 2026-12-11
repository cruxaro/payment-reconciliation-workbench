package storage

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/domain"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/ingestion"
)

func confirmFixture(t *testing.T, s *Store, account int64, serial int, format string, rows []domain.Evidence, checks []ingestion.StatementBalance) ImportResult {
	t.Helper()
	token := fmt.Sprintf("synthetic-%d", serial)
	report := ingestion.Result{Digest: fmt.Sprintf("%064x", serial+800), Rows: len(rows), Accepted: len(rows), BalanceChecks: checks}
	for i := range rows {
		rows[i].Row = i + 1
		rows[i].Format = format
	}
	if err := s.Stage(t.Context(), token, 1, account, format, report, rows); err != nil {
		t.Fatal(err)
	}
	var r ImportResult
	err := s.Write(t.Context(), func(tx pgx.Tx) error { var e error; r, e = Confirm(t.Context(), tx, 1, token); return e })
	if err != nil {
		t.Fatal(err)
	}
	return r
}
func TestPostgresJournalBalanceAfterIdentityResolution(t *testing.T) {
	s := openTest(t)
	rel, _, _ := createFixture(t, s)
	entry := func(id string, units int64) domain.Evidence {
		return domain.Evidence{SourceID: id, Currency: "USD", Net: units, Gross: units, Category: "ledger_posting", Journal: "synthetic", Effective: time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)}
	}
	// Raw total 0, authoritative total -100 after removing the repeated debit.
	a, b := entry("debit", 100), entry("credit", -200)
	r := confirmFixture(t, s, rel.LeftID, 1, "ledger_csv", []domain.Evidence{a, a, b}, nil)
	if r.Accepted != 0 || r.Quarantined != 2 || r.ExactDuplicates != 1 {
		t.Fatal(r)
	}
	// The identical debit is eligible once the source corrects the credit.
	b = entry("credit", -100)
	r = confirmFixture(t, s, rel.LeftID, 2, "ledger_csv", []domain.Evidence{a, b}, nil)
	if r.Accepted != 2 || r.Quarantined != 0 {
		t.Fatal(r)
	}
	// An exact historical debit cannot be used again to authorize a new credit.
	r = confirmFixture(t, s, rel.LeftID, 3, "ledger_csv", []domain.Evidence{a, entry("additional", -100)}, nil)
	if r.Accepted != 0 || r.Quarantined != 1 || r.ExactDuplicates != 1 {
		t.Fatal(r)
	}
	var sum string
	if err := s.DB.QueryRow(t.Context(), `SELECT coalesce(sum(net),0)::text FROM evidence WHERE source_namespace='ledger' AND NOT quarantined`).Scan(&sum); err != nil || sum != "0" {
		t.Fatal(sum, err)
	}
}
func TestPostgresReexportControlBlocksRelatedPeriod(t *testing.T) {
	s := openTest(t)
	rel, _, _ := createFixture(t, s)
	ctx := t.Context()
	row := domain.Evidence{SourceID: "bank-sample", Currency: "USD", Category: "bank_credit", Net: 300, Gross: 300, Effective: time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)}
	c := ingestion.StatementBalance{Statement: 1, Status: "verified", Currency: "USD", Opening: "0", Closing: "300", Movement: "300", Difference: "0"}
	first := confirmFixture(t, s, rel.RightID, 1, "camt053", []domain.Evidence{row}, []ingestion.StatementBalance{c})
	c.Status, c.Closing, c.Difference = "mismatch", "301", "1"
	newer := confirmFixture(t, s, rel.RightID, 2, "camt053", []domain.Evidence{row}, []ingestion.StatementBalance{c})
	if newer.ID == first.ID || newer.ExactDuplicates != 1 || newer.Accepted != 0 {
		t.Fatal(newer)
	}
	var period int64
	if err := s.DB.QueryRow(ctx, `INSERT INTO close_period(relationship_id,date_from,date_to) VALUES($1,'2026-01-01','2026-02-01') RETURNING id`, rel.ID).Scan(&period); err != nil {
		t.Fatal(err)
	}
	ck, scope, err := CheckPeriod(ctx, s.DB, period)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(ck.Blockers, " "), "source exceptions") {
		t.Fatal(ck)
	}
	snapshot, err := collectClose(ctx, s.DB, period, scope)
	if err != nil || !strings.Contains(string(snapshot), "statement_balance_mismatch") || !strings.Contains(string(snapshot), fmt.Sprintf("%064x", 802)) {
		t.Fatal(err, "missing repeated import or source exception in snapshot")
	}
}

func TestPostgresJournalConservationAcrossRowOrders(t *testing.T) {
	s := openTest(t)
	r, _, _ := createFixture(t, s)
	// Randomize both sides and duplicate placement across 200 independent
	// journals. Conflicting reuse across two incoming journals taints both.
	rng := rand.New(rand.NewSource(1403))
	items := make([]domain.Evidence, 0, 650)
	mk := func(j, id string, n int64) domain.Evidence {
		return domain.Evidence{SourceID: id, Journal: j, Currency: "USD", Category: "ledger_posting", Gross: n, Net: n, Effective: time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)}
	}
	for i := range 200 {
		j := fmt.Sprintf("j%d", i)
		amount := int64(rng.Intn(1_000_000) + 1)
		d, c := mk(j, j+"d", amount), mk(j, j+"c", -amount)
		items = append(items, d, c)
		if rng.Intn(2) == 0 {
			items = append(items, d)
		} else {
			items = append(items, c)
		}
	}
	items = append(items, mk("ambig-a", "same", 12), mk("ambig-a", "a-credit", -12), mk("ambig-b", "same", 15), mk("ambig-b", "b-credit", -15))
	rng.Shuffle(len(items), func(i, j int) { items[i], items[j] = items[j], items[i] })
	got := confirmFixture(t, s, r.LeftID, 4, "ledger_csv", items, nil)
	if got.Accepted != 400 || got.Quarantined != 4 || got.ExactDuplicates != 200 {
		t.Fatal(got.Accepted, got.Quarantined, got.ExactDuplicates)
	}
	var bad int
	if err := s.DB.QueryRow(t.Context(), `SELECT count(*) FROM (SELECT body->>'Journal' FROM evidence WHERE import_id=$1 AND NOT quarantined GROUP BY body->>'Journal',currency HAVING sum(net)<>0) bad`, got.ID).Scan(&bad); err != nil || bad != 0 {
		t.Fatal(bad, err)
	}
}
