package storage

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/audit"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/domain"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/ingestion"
)

const stripeFile = "balance_transaction_id,source_id,reporting_category,currency,gross,fee,net,created_utc,automatic_payout_id\n" +
	"txn_a,ch_a,charge,USD,1.00,0.10,0.90,2026-01-03,po_a\n"
const stripeSummary = "reporting_category,currency,count,gross,fee,net\ncharge,USD,1,1.00,0.10,0.90\n"

func stageStripeReport(t *testing.T, s *Store, token, itemized, summary string, account int64) ingestion.Result {
	t.Helper()
	var items []domain.Evidence
	r, err := ingestion.Parse(strings.NewReader(itemized), ingestion.Profile{Format: "stripe_itemized"}, 10,
		func(e domain.Evidence) error { items = append(items, e); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if summary != "" {
		r.StripeControl, err = ingestion.CompareStripeSummary(strings.NewReader(summary), items, r, account, "2026-01-01", "2026-02-01")
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Stage(t.Context(), token, 1, account, "stripe_itemized", r, items); err != nil {
		t.Fatal(err)
	}
	return r
}

func confirmStripeReport(t *testing.T, s *Store, token string, reject bool) ImportResult {
	t.Helper()
	ctx := t.Context()
	var out ImportResult
	var before, after [4]int64
	counts := func(dest *[4]int64) {
		t.Helper()
		err := s.DB.QueryRow(ctx, `SELECT (SELECT count(*) FROM import_batch),(SELECT count(*) FROM evidence),(SELECT count(*) FROM stripe_report_control),(SELECT seq FROM audit_cursor)`).Scan(&dest[0], &dest[1], &dest[2], &dest[3])
		if err != nil {
			t.Fatal(err)
		}
	}
	if reject {
		counts(&before)
	}
	err := s.Write(ctx, func(tx pgx.Tx) error { var err error; out, err = Confirm(ctx, tx, 1, token); return err })
	if reject {
		if !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("expected conflict confirming %s, got %v", token, err)
		}
		counts(&after)
		if before != after {
			t.Fatalf("failed control changed authoritative rows or audit head: %v to %v", before, after)
		}
	} else if err != nil {
		t.Fatalf("confirm %s: %v", token, err)
	}
	return out
}

func TestPostgresStripeControlConfirmation(t *testing.T) {
	s := openTest(t)
	createFixture(t, s)
	ctx := t.Context()
	initial := stageStripeReport(t, s, "initial", stripeFile, stripeSummary, 1)
	first := confirmStripeReport(t, s, "initial", false)
	if first.Accepted != 1 || first.Duplicate {
		t.Fatal(first)
	}
	stageStripeReport(t, s, "repeated", stripeFile, stripeSummary, 1)
	repeat := confirmStripeReport(t, s, "repeated", false)
	if !repeat.Duplicate || repeat.ID != first.ID {
		t.Fatal(repeat)
	}
	var count, events int
	var recorded ingestion.StripeControl
	if err := s.DB.QueryRow(ctx, `SELECT count(*) OVER (),result,(SELECT count(*) FROM audit_event WHERE action='report_control.verified') FROM stripe_report_control WHERE import_id=$1`, first.ID).Scan(&count, &recorded, &events); err != nil ||
		count != 1 || events != 1 || recorded.SummarySHA256 != initial.StripeControl.SummarySHA256 || recorded.ItemizedSHA256 != initial.Digest || recorded.AccountID != 1 ||
		recorded.Status != "verified" || len(recorded.Groups) != 1 || !recorded.Groups[0].Match || recorded.Groups[0].Actual.Net != "90" {
		t.Fatal(count, events, recorded, err)
	}

	mismatch := strings.Replace(stripeSummary, ",1,1.00", ",2,1.00", 1)
	for _, tc := range []struct{ token, file string }{{"mismatched-new", strings.Replace(stripeFile, "txn_a", "txn_new", 1)}, {"mismatched-original", stripeFile}} {
		r := stageStripeReport(t, s, tc.token, tc.file, mismatch, 1)
		if r.StripeControl.Status != "mismatch" {
			t.Fatal(r.StripeControl)
		}
		confirmStripeReport(t, s, tc.token, true)
	}
	// Each file balances against its own summary. The same stable source
	// identity already has a different canonical amount in this account.
	changed := strings.ReplaceAll(strings.ReplaceAll(stripeFile, "1.00", "2.00"), "0.90", "1.90")
	changedSummary := strings.ReplaceAll(strings.ReplaceAll(stripeSummary, "1.00", "2.00"), "0.90", "1.90")
	r := stageStripeReport(t, s, "new-conflict", changed, changedSummary, 1)
	if r.StripeControl.Status != "verified" {
		t.Fatal(r.StripeControl)
	}
	confirmStripeReport(t, s, "new-conflict", true)
	stageStripeReport(t, s, "quarantine", changed, "", 1)
	conflict := confirmStripeReport(t, s, "quarantine", false)
	if conflict.Conflicts != 1 || conflict.Quarantined != 1 {
		t.Fatal(conflict)
	}
	stageStripeReport(t, s, "late-conflict", changed, changedSummary, 1)
	confirmStripeReport(t, s, "late-conflict", true)

	// The same bytes imported to a separate configured processor refer to a
	// separate source account and get their own file identity and evidence.
	executeSQL(t, s, `INSERT INTO account(entity_id,kind,label) VALUES(1,'processor','Second processor')`)
	stageStripeReport(t, s, "other-account", stripeFile, stripeSummary, 3)
	other := confirmStripeReport(t, s, "other-account", false)
	if other.ID == first.ID || other.Accepted != 1 || other.Report.StripeControl.AccountID != 3 {
		t.Fatal(other)
	}
}

func TestPostgresStripeLateControlAndHistory(t *testing.T) {
	s := openTest(t)
	rel, _, _ := createFixture(t, s)
	ctx := t.Context()
	stageStripeReport(t, s, "initial", stripeFile, "", 1)
	first := confirmStripeReport(t, s, "initial", false)
	late := stageStripeReport(t, s, "attach", stripeFile, stripeSummary, 1)
	attached := confirmStripeReport(t, s, "attach", false)
	if !attached.Duplicate || attached.ID != first.ID {
		t.Fatal(attached)
	}

	// A fresh byte digest can consist entirely of records already in the
	// original import. Its independent control must follow that membership.
	stageStripeReport(t, s, "overlap", stripeFile+"\n", stripeSummary, 1)
	overlap := confirmStripeReport(t, s, "overlap", false)
	if overlap.Duplicate || overlap.ID == first.ID || overlap.ExactDuplicates != 1 || overlap.Accepted != 0 {
		t.Fatal(overlap)
	}
	otherCurrency := strings.ReplaceAll(strings.ReplaceAll(stripeFile, "USD", "EUR"), "txn_a", "txn_eur")
	stageStripeReport(t, s, "euros", otherCurrency, strings.ReplaceAll(stripeSummary, "USD", "EUR"), 1)
	confirmStripeReport(t, s, "euros", false)

	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	input := RunInput{RelationshipID: rel.ID, From: from, To: from.AddDate(0, 1, 0)}
	var period int64
	if err := s.Write(ctx, func(tx pgx.Tx) error {
		var err error
		period, err = NewPeriod(ctx, tx, 1, input)
		if err != nil {
			return err
		}
		_, err = Queue(ctx, tx, 1, input)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	job, err := s.Claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.execute(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := s.Write(ctx, func(tx pgx.Tx) error {
		if _, err := PreparePeriod(ctx, tx, 1, period); err != nil {
			return err
		}
		_, err := ClosePeriod(ctx, tx, 2, period)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var snapshot int64
	var controls []struct {
		ImportID int64 `json:"import_id"`
		Result   ingestion.StripeControl
	}
	if err := s.DB.QueryRow(ctx, `SELECT id,body->'report_controls' FROM close_snapshot WHERE period_id=$1`, period).Scan(&snapshot, &controls); err != nil ||
		len(controls) != 2 || controls[0].ImportID != first.ID || controls[1].ImportID != overlap.ID || controls[0].Result.ItemizedSHA256 != late.Digest || controls[0].Result.SummarySHA256 != late.StripeControl.SummarySHA256 || controls[1].Result.ItemizedSHA256 != overlap.Report.Digest {
		t.Fatal(controls, err)
	}
	bundle, err := s.EvidenceBundle(ctx, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := audit.VerifyBundle(bytes.NewReader(bundle), int64(len(bundle)), ""); err != nil {
		t.Fatal(err)
	}

	// Attach independent, arithmetically equivalent summary files to the
	// existing import up to the per-import cap. Exact retries remain valid.
	for n := 2; n <= 16; n++ {
		token := fmt.Sprintf("attachment-%d", n)
		stageStripeReport(t, s, token, stripeFile, stripeSummary+strings.Repeat("\n", n), 1)
		confirmStripeReport(t, s, token, false)
	}
	stageStripeReport(t, s, "too-many", stripeFile, stripeSummary+strings.Repeat("\n", 17), 1)
	confirmStripeReport(t, s, "too-many", true)
	stageStripeReport(t, s, "same-at-cap", stripeFile, stripeSummary, 1)
	confirmStripeReport(t, s, "same-at-cap", false)
	oldBundle, err := s.EvidenceBundle(ctx, snapshot)
	if err != nil || !bytes.Equal(bundle, oldBundle) {
		t.Fatal("late control changed an existing close bundle", err)
	}
}

func TestPostgresStripeDuplicateRequiresOriginalMembership(t *testing.T) {
	s := openTest(t)
	createFixture(t, s)
	ctx := t.Context()
	file := strings.Replace(stripeFile, "automatic_payout_id\n", "automatic_payout_id,alternate_gross,alternate_net\n", 1)
	file = strings.Replace(file, "po_a\n", "po_a,3.00,2.90\n", 1)
	stageStripeReport(t, s, "original", file, "", 1)
	first := confirmStripeReport(t, s, "original", false)
	alternate := ingestion.Profile{Format: "stripe_itemized", Columns: map[string]string{"gross": "alternate_gross", "net": "alternate_net"}}
	var changed []domain.Evidence
	report, err := ingestion.Parse(strings.NewReader(file), alternate, 10, func(e domain.Evidence) error { changed = append(changed, e); return nil })
	if err != nil {
		t.Fatal(err)
	}
	newSummary := strings.Replace(strings.Replace(stripeSummary, "1.00", "3.00", 1), "0.90", "2.90", 1)
	report.StripeControl, err = ingestion.CompareStripeSummary(strings.NewReader(newSummary), changed, report, 1, "2026-01-01", "2026-02-01")
	if err != nil || report.Digest != first.Report.Digest || report.StripeControl.Status != "verified" || report.StripeControl.Groups[0].Actual.Net != "290" {
		t.Fatal(report, err)
	}
	if err := s.Stage(ctx, "different-mapping", 1, 1, "stripe_itemized", report, changed); err != nil {
		t.Fatal(err)
	}
	confirmStripeReport(t, s, "different-mapping", true)
	stageStripeReport(t, s, "same-mapping", file, stripeSummary, 1)
	confirmStripeReport(t, s, "same-mapping", false)

	// Migration 007 marks historical batches whose repeated source rows
	// were counted without preserving the links to original evidence.
	// Model the stored v0.1 batch followed by the migration's backfill.
	legacyFile := file + "\n\n"
	legacyReport := stageStripeReport(t, s, "legacy-attachment", legacyFile, stripeSummary, 1)
	var legacyBatch int64
	if err := s.Write(ctx, func(tx pgx.Tx) error {
		seq, err := Append(ctx, tx, 1, "import.confirmed", map[string]any{"account": 1, "digest": legacyReport.Digest, "duplicates": 1})
		if err != nil {
			return err
		}
		legacy := ImportResult{ExactDuplicates: 1, Report: legacyReport}
		legacy.Report.StripeControl = nil
		if err := tx.QueryRow(ctx, `INSERT INTO import_batch(account_id,user_id,format,digest,audit_seq,result) VALUES(1,1,'stripe_itemized',$1,$2,$3) RETURNING id`, legacyReport.Digest, seq, legacy).Scan(&legacyBatch); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO historical_import_scope SELECT id FROM import_batch WHERE id=$1 AND (result->>'ExactDuplicates')::int>0`, legacyBatch)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	confirmStripeReport(t, s, "legacy-attachment", true)

	// A post-migration re-export of the same evidence has an explicit
	// membership link. A later verified summary can follow that link.
	reexport := file + "\n"
	stageStripeReport(t, s, "new-export", reexport, "", 1)
	repeated := confirmStripeReport(t, s, "new-export", false)
	if repeated.ExactDuplicates != 1 || repeated.Accepted != 0 {
		t.Fatal(repeated)
	}
	stageStripeReport(t, s, "new-export-control", reexport, stripeSummary, 1)
	valid := confirmStripeReport(t, s, "new-export-control", false)
	if !valid.Duplicate || valid.ID != repeated.ID {
		t.Fatal(valid)
	}
}
