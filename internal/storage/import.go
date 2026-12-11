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
	// Reclaim a bounded batch of expired, non-authoritative previews.
	_, err := s.DB.Exec(ctx, `DELETE FROM import_preview WHERE token IN(SELECT token FROM import_preview WHERE expires_at<=clock_timestamp() ORDER BY expires_at LIMIT 32 FOR UPDATE SKIP LOCKED)`)
	if err != nil {
		return err
	}
	_, err = s.DB.Exec(ctx, `INSERT INTO import_preview(token,user_id,account_id,format,digest,report,rows,expires_at)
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
	control := result.Report.StripeControl
	if control != nil && (control.Status != "verified" || format != "stripe_itemized" || control.AccountID != account || control.ItemizedSHA256 != digest) {
		return result, fmt.Errorf("%w: independent report totals must verify before confirmation", domain.ErrConflict)
	}
	if len(items) == 0 {
		return result, domain.ErrInvalid
	}
	err = tx.QueryRow(ctx, `SELECT id FROM import_batch WHERE account_id=$1 AND digest=$2`, account, digest).Scan(&result.ID)
	if err == nil {
		result.Duplicate = true
		if control != nil {
			if err = verifyReportMembership(ctx, tx, result.ID, items); err != nil {
				return result, err
			}
		}
		return result, recordReportControl(ctx, tx, actor, result.ID, control)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return result, err
	}
	namespace := strings.Split(format, "_")[0]
	if format == "camt053" {
		namespace = "bank"
	}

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
	repeatIDs := make([]string, 0)
	badJournals := make(map[string]bool)
	incomingJournal := make(map[string]string)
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
				repeatIDs = append(repeatIDs, item.SourceID)
				result.Report.Diagnostics = addDiagnostic(result.Report.Diagnostics, item.Row, "duplicate_source_record", "Same identity and canonical payload")
				continue
			}
			if existing != "" {
				result.Conflicts++
				if first := incomingJournal[item.SourceID]; first != "" {
					badJournals[first] = true
				}
				if item.Journal != "" {
					badJournals[item.Journal+"|"+item.Currency] = true
				}
				item.Quarantined = true
				issue = "conflicting_source_record"
				result.Report.Diagnostics = addDiagnostic(result.Report.Diagnostics, item.Row, issue, "Source identity already has different evidence")
			} else {
				exact[item.SourceID] = fingerprint
				if item.Journal != "" {
					incomingJournal[item.SourceID] = item.Journal + "|" + item.Currency
				}
			}
		}
		records = append(records, record{item, fingerprint, issue})
	}
	// Only new, admissible postings can change a journal's balance. Prior
	// postings remain immutable. A conflicted posting taints its incoming group.
	sums := make(map[string]*big.Int)
	for _, r := range records {
		if r.item.Journal == "" || r.item.Quarantined {
			continue
		}
		k := r.item.Journal + "|" + r.item.Currency
		if sums[k] == nil {
			sums[k] = new(big.Int)
		}
		sums[k].Add(sums[k], big.NewInt(r.item.Net))
	}
	for i := range records {
		r := &records[i]
		k := r.item.Journal + "|" + r.item.Currency
		if r.item.Journal != "" && (result.Report.Errors > 0 || badJournals[k] || sums[k] != nil && sums[k].Sign() != 0) {
			if r.issue == "" {
				r.issue = "unbalanced_source_journal"
				r.item.Category = "ledger_unbalanced"
			}
			r.item.Quarantined = true
			result.Report.Diagnostics = addDiagnostic(result.Report.Diagnostics, r.item.Row, "unbalanced_source_journal", "Unique new postings are unbalanced, incomplete or conflicted")
		}
		if r.item.Quarantined {
			result.Quarantined++
		} else {
			result.Accepted++
		}
	}
	if control != nil && (result.Conflicts != 0 || result.Quarantined != 0 || result.Report.Errors != 0) {
		return result, fmt.Errorf("%w: report contains conflicting or quarantined evidence", domain.ErrConflict)
	}
	seq, err := Append(ctx, tx, actor, "import.confirmed", map[string]any{"account": account, "digest": digest, "format": format, "normalization_version": result.Report.NormalizationVersion, "profile_sha256": result.Report.ProfileSHA256, "accepted": result.Accepted,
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
	if len(repeatIDs) > 0 {
		_, err = tx.Exec(ctx, `INSERT INTO import_repeat(import_id,evidence_id) SELECT $1,id FROM evidence WHERE account_id=$2 AND source_namespace=$3 AND NOT quarantined AND source_id=ANY($4) AND import_id<>$1`, result.ID, account, namespace, repeatIDs)
		if err != nil {
			return result, err
		}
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
	return result, recordReportControl(ctx, tx, actor, result.ID, control)
}

func addDiagnostic(list []ingestion.Diagnostic, row int, code, message string) []ingestion.Diagnostic {
	if len(list) >= ingestion.MaxDiagnostics {
		return list
	}
	return append(list, ingestion.Diagnostic{Row: row, Code: code, Message: message})
}

func recordReportControl(ctx context.Context, tx pgx.Tx, actor, batch int64, c *ingestion.StripeControl) error {
	if c == nil {
		return nil
	}
	var exists bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM stripe_report_control WHERE import_id=$1 AND summary_digest=$2 AND date_from=$3::text::date AND date_to=$4::text::date)`, batch, c.SummarySHA256, c.From, c.To).Scan(&exists)
	if err != nil || exists {
		return err
	}
	var n int
	if err = tx.QueryRow(ctx, `SELECT count(*) FROM stripe_report_control WHERE import_id=$1`, batch).Scan(&n); err != nil {
		return err
	}
	if n >= 16 {
		return fmt.Errorf("%w: an import supports at most 16 distinct verified controls", domain.ErrConflict)
	}
	var suitable bool
	if err = tx.QueryRow(ctx, `SELECT format='stripe_itemized' AND account_id=$2 AND digest=$3 AND (result->>'Conflicts')::int=0
  AND (result->>'Quarantined')::int=0 AND (result#>>'{Report,Errors}')::int=0 FROM import_batch WHERE id=$1`, batch, c.AccountID, c.ItemizedSHA256).Scan(&suitable); err != nil {
		return err
	}
	if !suitable {
		return fmt.Errorf("%w: original batch is ineligible for this control", domain.ErrConflict)
	}
	seq, err := Append(ctx, tx, actor, "report_control.verified", map[string]any{"import": batch, "account": c.AccountID, "itemized_sha256": c.ItemizedSHA256, "summary_sha256": c.SummarySHA256, "from": c.From, "to": c.To})
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO stripe_report_control(import_id,summary_digest,date_from,date_to,audit_seq,result) VALUES($1,$2,$3::text::date,$4::text::date,$5,$6)`, batch, c.SummarySHA256, c.From, c.To, seq, c)
	return err
}
