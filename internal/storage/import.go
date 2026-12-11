package storage

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/orivstelq/payment-reconciliation-workbench/internal/domain"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/ingestion"
)

type ImportResult struct {
	ID              int64
	Duplicate       bool
	Accepted        int
	Quarantined     int
	ExactDuplicates int
	Conflicts       int
	Report          ingestion.Result
}

func (s *Store) Stage(ctx context.Context, token string, user, account int64, format string, report ingestion.Result, items []domain.Evidence) error {
	_, err := s.DB.Exec(ctx, `INSERT INTO import_preview(token,user_id,account_id,format,digest,report,rows,expires_at)
  VALUES($1,$2,$3,$4,$5,$6,$7,clock_timestamp()+interval '30 minutes')`, token, user, account, format, report.Digest, report, items)
	return err
}

func Confirm(ctx context.Context, tx pgx.Tx, actor int64, token string) (ImportResult, error) {
	var result ImportResult
	var account int64
	var format, digest string
	var items []domain.Evidence
	err := tx.QueryRow(ctx, `SELECT account_id,format,digest,report,rows FROM import_preview WHERE token=$1 AND user_id=$2 AND expires_at>clock_timestamp()`,
		token, actor).Scan(&account, &format, &digest, &result.Report, &items)
	if err != nil {
		return result, err
	}
	result.Report.Sample = nil
	if len(items) == 0 {
		return result, domain.ErrInvalid
	}
	err = tx.QueryRow(ctx, `SELECT id FROM import_batch WHERE account_id=$1 AND digest=$2`, account, digest).Scan(&result.ID)
	if err == nil {
		result.Duplicate = true
		return result, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return result, err
	}
	namespace := strings.Split(format, "_")[0]
	if format == "camt053" {
		namespace = "bank"
	}
	journalIssues(items, &result)
	exact := make(map[string]string)
	keys := make([]string, 0, len(items))
	for _, item := range items {
		if item.SourceID != "" && !item.Quarantined {
			keys = append(keys, item.SourceID)
		}
	}
	known, err := tx.Query(ctx, `SELECT source_id,fingerprint FROM evidence WHERE account_id=$1 AND source_namespace=$2
  AND source_id=ANY($3) AND NOT quarantined`, account, namespace, keys)
	if err != nil {
		return result, err
	}
	for known.Next() {
		var key, value string
		if err := known.Scan(&key, &value); err != nil {
			known.Close()
			return result, err
		}
		exact[key] = value
	}
	known.Close()
	if err := known.Err(); err != nil {
		return result, err
	}
	type record struct {
		item               domain.Evidence
		fingerprint, issue string
	}
	records := make([]record, 0, len(items))
	for _, item := range items {
		fingerprint, err := ingestion.Fingerprint(item)
		if err != nil {
			return result, err
		}
		issue := ""
		if item.Quarantined {
			issue = "unsupported_category"
		}
		if item.Category == "ledger_unbalanced" {
			issue = "unbalanced_source_journal"
		}
		if item.SourceID != "" && !item.Quarantined {
			existing := exact[item.SourceID]
			if existing == fingerprint {
				result.ExactDuplicates++
				result.Report.Diagnostics = addDiagnostic(result.Report.Diagnostics, item.Row, "duplicate_source_record", "Same identity and canonical payload")
				continue
			}
			if existing != "" {
				result.Conflicts++
				item.Quarantined = true
				issue = "conflicting_source_record"
				result.Report.Diagnostics = addDiagnostic(result.Report.Diagnostics, item.Row, issue, "Source identity already has different evidence")
			} else {
				exact[item.SourceID] = fingerprint
			}
		}
		if item.Quarantined {
			result.Quarantined++
		} else {
			result.Accepted++
		}
		records = append(records, record{item, fingerprint, issue})
	}
	seq, err := Append(ctx, tx, actor, "import.confirmed", map[string]any{"account": account, "digest": digest, "format": format, "accepted": result.Accepted,
		"quarantined": result.Quarantined, "duplicates": result.ExactDuplicates, "conflicts": result.Conflicts, "invalid": result.Report.Errors})
	if err != nil {
		return result, err
	}
	err = tx.QueryRow(ctx, `INSERT INTO import_batch(account_id,user_id,format,digest,audit_seq,result) VALUES($1,$2,$3,$4,$5,$6) RETURNING id`,
		account, actor, format, digest, seq, result).Scan(&result.ID)
	if err != nil {
		return result, err
	}
	batch := &pgx.Batch{}
	for _, record := range records {
		item := record.item
		batch.Queue(`INSERT INTO evidence(account_id,import_id,audit_seq,row_number,source_namespace,source_id,reference,related,payout,currency,category,effective,gross,net,quarantined,fingerprint,body)
  VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)`,
			account, result.ID, seq, item.Row, namespace, item.SourceID, item.Reference, item.Related, item.Payout, item.Currency, item.Category, item.Effective, item.Gross, item.Net, item.Quarantined, record.fingerprint, item)
	}
	sent := tx.SendBatch(ctx, batch)
	if err := sent.Close(); err != nil {
		return result, err
	}
	for _, record := range records {
		if record.issue == "" {
			continue
		}
		detail := map[string]any{"row": record.item.Row, "source_category": record.item.SourceCategory}
		if _, err := tx.Exec(ctx, `INSERT INTO exception(scope_key,evidence_id,import_id,kind,severity,detail)
   SELECT $1,id,$2,$3,'warning',$4 FROM evidence WHERE import_id=$2 AND row_number=$5`,
			fmt.Sprintf("import:%d:%d", result.ID, record.item.Row), result.ID, record.issue, detail, record.item.Row); err != nil {
			return result, err
		}
	}
	if result.Report.Errors > 0 {
		if _, err := tx.Exec(ctx, `INSERT INTO exception(scope_key,import_id,kind,severity,detail) VALUES($1,$2,'invalid_source_rows','error',$3)`,
			fmt.Sprintf("import:%d:invalid", result.ID), result.ID, map[string]int{"invalid_rows": result.Report.Errors}); err != nil {
			return result, err
		}
	}
	for _, check := range result.Report.BalanceChecks {
		if check.Status != "mismatch" && check.Status != "unverified" {
			continue
		}
		if _, err := tx.Exec(ctx, `INSERT INTO exception(scope_key,import_id,kind,severity,detail) VALUES($1,$2,$3,'warning',$4)`,
			fmt.Sprintf("import:%d:balance:%d", result.ID, check.Statement), result.ID, "statement_balance_"+check.Status, check); err != nil {
			return result, err
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO exception(scope_key,relationship_id,evidence_id,import_id,kind,severity,detail)
  SELECT 'late:'||p.id||':'||e.id,p.relationship_id,e.id,$1,'late_arriving_evidence','warning',jsonb_build_object('period_id',p.id)
  FROM evidence e JOIN relationship r ON e.account_id IN (r.left_id,r.right_id) AND r.currency=e.currency
   AND (r.kind<>'ledger_activity' OR e.category NOT IN ('payout_failed','payout_reversed'))
  JOIN close_period p ON p.relationship_id=r.id AND p.state='closed'
  AND (e.effective>=p.date_from AND e.effective<p.date_to OR
    (e.payout<>'' AND e.category IN ('payout_failed','payout_reversed') AND NOT e.quarantined AND EXISTS (
      SELECT 1 FROM evidence prior WHERE prior.account_id=e.account_id AND prior.currency=e.currency AND prior.payout=e.payout
       AND prior.effective>=p.date_from AND prior.effective<p.date_to AND NOT prior.quarantined)))
  WHERE e.import_id=$1 ON CONFLICT(scope_key) DO NOTHING`, result.ID); err != nil {
		return result, err
	}
	return result, nil
}

func addDiagnostic(list []ingestion.Diagnostic, row int, code, message string) []ingestion.Diagnostic {
	if len(list) >= ingestion.MaxDiagnostics {
		return list
	}
	return append(list, ingestion.Diagnostic{Row: row, Code: code, Message: message})
}

func journalIssues(items []domain.Evidence, result *ImportResult) {
	sums := make(map[string]*big.Int)
	for _, item := range items {
		if item.Journal == "" {
			continue
		}
		key := item.Journal + ":" + item.Currency
		if sums[key] == nil {
			sums[key] = new(big.Int)
		}
		sums[key].Add(sums[key], big.NewInt(item.Net))
	}
	for i := range items {
		e := &items[i]
		if e.Journal == "" {
			continue
		}
		if sums[e.Journal+":"+e.Currency].Sign() != 0 || result.Report.Errors != 0 {
			e.Quarantined = true
			e.Category = "ledger_unbalanced"
			result.Report.Diagnostics = addDiagnostic(result.Report.Diagnostics, e.Row, "unbalanced_source_journal", "Journal is unbalanced or the file has invalid rows")
		}
	}
}
