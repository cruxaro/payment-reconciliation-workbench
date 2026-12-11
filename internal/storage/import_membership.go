package storage

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/domain"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/ingestion"
)

// verifyReportMembership binds a late control to the original interpretation
// of an itemized export. The same file bytes can produce different canonical
// rows when an operator changes column mappings or the report time zone.
func verifyReportMembership(ctx context.Context, tx pgx.Tx, batch int64, items []domain.Evidence) error {
	const maxItems = 200000
	mismatch := fmt.Errorf("%w: itemized rows differ from the original import", domain.ErrConflict)
	if len(items) == 0 || len(items) > maxItems {
		return mismatch
	}
	var account int64
	var eligible bool
	err := tx.QueryRow(ctx, `SELECT b.account_id, b.format='stripe_itemized' AND NOT EXISTS (
      SELECT 1 FROM historical_import_scope h WHERE h.import_id=b.id)
    FROM import_batch b WHERE b.id=$1`, batch).Scan(&account, &eligible)
	if err != nil {
		return err
	}
	if !eligible {
		// Earlier imports with repeated rows lack their original membership.
		return fmt.Errorf("%w: original itemized membership cannot be established", domain.ErrConflict)
	}
	fingerprints := make(map[string]string, len(items))
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if item.Quarantined || item.Format != "stripe_itemized" || ingestion.Ref(item.SourceID) == "" ||
			item.AccountID != 0 && item.AccountID != account {
			return mismatch
		}
		if _, duplicate := fingerprints[item.SourceID]; duplicate {
			return mismatch
		}
		fingerprint, err := ingestion.Fingerprint(item)
		if err != nil {
			return err
		}
		fingerprints[item.SourceID] = fingerprint
	}
	// Include repeated records through their explicit link to the previously
	// admitted evidence. A current account-wide identity lookup would also
	// match valid records that never belonged to this export.
	rows, err := tx.Query(ctx, `SELECT source_id,fingerprint,account_id=$2 AND source_namespace='stripe' AND NOT quarantined FROM evidence WHERE import_id=$1
    UNION ALL
    SELECT e.source_id,e.fingerprint,e.account_id=$2 AND e.source_namespace='stripe' AND NOT e.quarantined
    FROM import_repeat r JOIN evidence e ON e.id=r.evidence_id WHERE r.import_id=$1
    LIMIT $3`, batch, account, len(items)+1)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, fingerprint string
		var inScope bool
		if err := rows.Scan(&id, &fingerprint, &inScope); err != nil {
			return err
		}
		if !inScope || fingerprints[id] != fingerprint {
			return mismatch
		}
		delete(fingerprints, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(fingerprints) != 0 {
		return mismatch
	}
	return nil
}
