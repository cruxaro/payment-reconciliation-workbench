package storage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/orivstelq/payment-reconciliation-workbench/internal/domain"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/ingestion"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/money"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/scenario"
)

func TestPostgresGeneratedThreeStageReconciliation(t *testing.T) {
	if os.Getenv("WORKBENCH_SCENARIO_TEST") != "1" {
		t.Skip("set WORKBENCH_SCENARIO_TEST=1 to run the larger fixture")
	}
	const days, transactions = 24, 420
	directory := filepath.Join(t.TempDir(), "fixture")
	if err := scenario.Generate(scenario.Options{Seed: 42, Days: days, Transactions: transactions, Directory: directory}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(directory, "expected.json"))
	if err != nil {
		t.Fatal(err)
	}
	var oracle []scenario.Totals
	if err := json.Unmarshal(raw, &oracle); err != nil || len(oracle) != 3 || oracle[0].Currency != "USD" {
		t.Fatal(oracle, err)
	}
	expected := oracle[0]
	ctx := t.Context()
	s := openTest(t)
	executeSQL(t, s, `INSERT INTO organization VALUES(1,'Synthetic scale fixture');
 INSERT INTO app_user(username,password_hash,role) VALUES('fixture.operator','unused-test-hash','administrator')`)
	from := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 0, days+7)
	var processor, ledger, bank, ledgerStage, activityStage, bankStage int64
	if err := s.Write(ctx, func(tx pgx.Tx) error {
		var configureErr error
		configure := func(kind string, in Configuration) int64 {
			if configureErr != nil {
				return 0
			}
			var id int64
			id, configureErr = Configure(ctx, tx, 1, kind, in)
			return id
		}
		entity := configure("entities", Configuration{Label: "Scale fixture"})
		processor = configure("accounts", Configuration{Kind: "processor", Label: "Processor", EntityID: entity})
		ledger = configure("accounts", Configuration{Kind: "ledger", Label: "Ledger", EntityID: entity, SourceRef: "processor_receivable"})
		bank = configure("accounts", Configuration{Kind: "bank", Label: "Bank", EntityID: entity})
		ledgerStage = configure("relationships", Configuration{Kind: domain.LedgerActivity, Label: "Ledger to processor", EntityID: entity, Currency: "USD", LeftID: ledger, RightID: processor})
		activityStage = configure("relationships", Configuration{Kind: domain.ActivityPayout, Label: "Activity to payout", EntityID: entity, Currency: "USD", LeftID: processor, RightID: processor})
		bankStage = configure("relationships", Configuration{Kind: domain.PayoutBank, Label: "Payout to bank", EntityID: entity, Currency: "USD", LeftID: processor, RightID: bank})
		configure("fee-schedules", Configuration{AccountID: processor, Currency: "USD", Category: "charge_captured", Effective: from,
			Fee: &money.Fee{Numerator: 29, Denominator: 1000, Fixed: 30, Rounding: "half_up"}})
		return configureErr
	}); err != nil {
		t.Fatal(err)
	}
	for _, input := range []struct {
		file, format string
		account      int64
	}{{"stripe", "stripe_itemized", processor}, {"ledger", "ledger_csv", ledger}, {"payout", "payout_control", processor}, {"bank", "bank_csv", bank}} {
		started := time.Now()
		file, err := os.Open(filepath.Join(directory, "USD-"+input.file+".csv"))
		if err != nil {
			t.Fatal(err)
		}
		var items []domain.Evidence
		report, err := ingestion.Parse(file, ingestion.Profile{Format: input.format}, 50000, func(item domain.Evidence) error {
			items = append(items, item)
			return nil
		})
		closeErr := file.Close()
		if err != nil || closeErr != nil || report.Errors != 0 {
			t.Fatal(report, err, closeErr)
		}
		if err := s.Stage(ctx, input.file, 1, input.account, input.format, report, items); err != nil {
			t.Fatal(err)
		}
		if err := s.Write(ctx, func(tx pgx.Tx) error { _, err := Confirm(ctx, tx, 1, input.file); return err }); err != nil {
			t.Fatal(err)
		}
		t.Logf("imported %s, %d records in %s", input.file, report.Rows, time.Since(started))
	}

	for _, step := range []struct {
		name string
		id   int64
	}{
		{"ledger to activity", ledgerStage}, {"activity to payout", activityStage}, {"payout to bank", bankStage},
	} {
		started := time.Now()
		if err := s.Write(ctx, func(tx pgx.Tx) error {
			_, err := Queue(ctx, tx, 1, RunInput{RelationshipID: step.id, From: from, To: to})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		job, err := s.Claim(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.execute(ctx, job); err != nil {
			t.Fatal(step.name, err)
		}
		t.Logf("verified %s in %s", step.name, time.Since(started))
	}
	assertCount := func(query string, id int64, want int) {
		t.Helper()
		var got int
		if err := s.DB.QueryRow(ctx, query, id).Scan(&got); err != nil || got != want {
			t.Fatalf("relationship %d got %d, want %d: %v", id, got, want, err)
		}
	}
	const matchCount = `SELECT count(*) FROM match_group WHERE relationship_id=$1`
	assertCount(matchCount, ledgerStage, expected.Captures-expected.LedgerGaps+days*(transactions/53))
	assertCount(matchCount, activityStage, expected.Payouts)
	assertCount(matchCount, bankStage, expected.Payouts-expected.MissingDeposits)
	assertCount(`SELECT count(*) FROM exception WHERE relationship_id=$1 AND kind='fee_variance'`, ledgerStage, expected.FeeErrors)
	assertCount(`SELECT count(*) FROM exception WHERE relationship_id=$1 AND kind IN ('missing_in_ledger','pending_in_settlement_window')`, ledgerStage, expected.LedgerGaps)
	assertCount(`SELECT count(*) FROM exception WHERE relationship_id=$1 AND kind IN ('missing_in_bank','pending_in_settlement_window')`, bankStage, expected.MissingDeposits)
	units, err := money.Parse("USD", expected.Net)
	if err != nil {
		t.Fatal(err)
	}
	var net int64
	if err := s.DB.QueryRow(ctx, `SELECT coalesce(sum(units),0)::bigint FROM allocation WHERE relationship_id=$1 AND side='right'`, activityStage).Scan(&net); err != nil || net != units {
		t.Fatalf("payout units %d, oracle %d: %v", net, units, err)
	}
}
