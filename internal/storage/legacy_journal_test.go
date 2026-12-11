package storage

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/domain"
	"github.com/orivstelq/payment-reconciliation-workbench/migrations"
)

func TestPostgresLegacyJournalImbalanceAtUpgrade(t *testing.T) {
	s := openTest(t)
	ctx := t.Context()
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	// Build v0.1.0 in a separate rollback-only schema before applying the upgrade.
	schema := pgx.Identifier{fmt.Sprintf("legacy_journal_%d", time.Now().UnixNano())}.Sanitize()
	exec("CREATE SCHEMA " + schema)
	exec("SET LOCAL search_path TO " + schema)
	files, err := migrations.Files.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	apply := func(upgrade bool) {
		t.Helper()
		for _, file := range files {
			if (file.Name() >= "007") != upgrade {
				continue
			}
			body, err := migrations.Files.ReadFile(file.Name())
			if err != nil {
				t.Fatal(err)
			}
			exec(string(body))
		}
	}
	apply(false)
	exec(`INSERT INTO entity(label) VALUES('sample');
 INSERT INTO app_user(username,password_hash,role) VALUES('sample','unused-test-hash','operator');
 INSERT INTO account(entity_id,kind,label) VALUES(1,'ledger','A'),(1,'processor','B'),(1,'ledger','C');
 INSERT INTO relationship(entity_id,label,kind,currency,left_id,right_id) VALUES
  (1,'USD A','ledger_activity','USD',1,2),(1,'EUR A','ledger_activity','EUR',1,2),(1,'USD C','ledger_activity','USD',3,2)`)
	seq, err := Append(ctx, tx, 1, "import.confirmed", map[string]any{"duplicates": 1})
	if err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO import_batch(account_id,user_id,format,digest,audit_seq,result)
 VALUES(1,1,'ledger_csv',repeat('a',64),$1,'{"ExactDuplicates":1}'),(3,1,'ledger_csv',repeat('b',64),$1,'{}')`, seq)
	post := func(batch, account, row, units int, currency, date, journal string, quarantined bool) {
		t.Helper()
		exec(`INSERT INTO evidence(account_id,import_id,row_number,audit_seq,source_namespace,source_id,reference,related,payout,currency,category,effective,gross,net,quarantined,fingerprint,body)
  VALUES($1,$2,$3,$4,'ledger',$5,'','','',$6,'ledger_posting',$7,$8,$8,$9,repeat('a',64),jsonb_build_object('Journal',$10::text))`,
			account, batch, row, seq, fmt.Sprintf("posting-%d", row), currency, date, units, quarantined, journal)
	}
	// A raw journal contained +100, +100 (same posting), -200. The old
	// importer summed all three but persisted only rows 1 and 3.
	post(1, 1, 1, 100, "USD", "2026-01-03", "legacy", false)
	post(1, 1, 3, -200, "USD", "2026-03-03", "legacy", false)
	post(1, 1, 4, 100, "USD", "2026-04-03", "legacy", true)
	post(1, 1, 5, 75, "EUR", "2026-03-03", "legacy", false)
	post(1, 1, 6, -75, "EUR", "2026-03-03", "legacy", false)
	post(2, 3, 1, 200, "USD", "2026-03-03", "legacy", false)
	post(2, 3, 2, -200, "USD", "2026-03-03", "legacy", false)
	exec(`INSERT INTO close_period(relationship_id,state,date_from,date_to) VALUES
  (1,'closed','2026-01-01','2026-02-01'),(1,'open','2026-02-01','2026-03-01'),
  (1,'prepared','2026-03-01','2026-04-01'),(1,'open','2026-04-01','2026-05-01'),
  (1,'open','2026-05-01','2026-06-01'),(2,'open','2026-03-01','2026-04-01'),
  (3,'open','2026-03-01','2026-04-01');
 INSERT INTO rule(relationship_id,window_days,max_pool,max_subset,budget) VALUES(1,5,60,8,40000)`)
	exec(`INSERT INTO job(relationship_id,rule_id,requester,cutoff,date_from,date_to,state)
 VALUES(1,1,1,$1,'2026-03-01','2026-04-01','succeeded')`, seq)
	exec(`INSERT INTO close_snapshot(period_id,cutoff,audit_seq,body) VALUES(1,$1,$1,'{"sample":"pre-upgrade"}')`, seq)
	var snapshot string
	if err := tx.QueryRow(ctx, "SELECT body::text FROM close_snapshot WHERE period_id=1").Scan(&snapshot); err != nil {
		t.Fatal(err)
	}
	apply(true)
	var net string
	var groups int
	if err := tx.QueryRow(ctx, `SELECT count(*),min(net_units)::text FROM historical_ledger_imbalance`).Scan(&groups, &net); err != nil || groups != 1 || net != "-100" {
		t.Fatal(groups, net, err)
	}
	exec(`INSERT INTO import_batch(account_id,user_id,format,digest,audit_seq,result) VALUES(1,1,'ledger_csv',repeat('c',64),$1,'{}')`, seq)
	post(3, 1, 8, 25, "USD", "2026-05-03", "legacy", false)
	post(3, 1, 9, -25, "USD", "2026-05-03", "legacy", false)
	for id := int64(1); id <= 7; id++ {
		check, _, err := CheckPeriod(ctx, tx, id)
		if err != nil {
			t.Fatal(err)
		}
		blocked := strings.Contains(strings.Join(check.Blockers, " "), "historical ledger journal")
		if blocked != (id == 3) || (id == 3 && len(check.Blockers) != 1) || (id == 1 && check.State != "closed") {
			t.Fatalf("period %d: %+v", id, check)
		}
	}
	if check, err := ClosePeriod(ctx, tx, 1, 3); !errors.Is(err, domain.ErrConflict) || !strings.Contains(strings.Join(check.Blockers, " "), "historical ledger journal") {
		t.Fatal(check, err)
	}
	var same bool
	if err := tx.QueryRow(ctx, "SELECT body::text=$1 AND audit_seq=$2 AND cutoff=$2 FROM close_snapshot WHERE period_id=1", snapshot, seq).Scan(&same); err != nil || !same {
		t.Fatal("historical snapshot changed", err)
	}
}
