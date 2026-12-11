// Package storage owns persistence, financial commit boundaries and durable jobs.
package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/orivstelq/payment-reconciliation-workbench/internal/audit"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/domain"
	"github.com/orivstelq/payment-reconciliation-workbench/migrations"
)

type Store struct{ DB *pgxpool.Pool }

func Open(ctx context.Context, url string) (*Store, error) {
	config, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	config.MaxConns = 12
	config.ConnConfig.RuntimeParams["timezone"] = "UTC"
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return &Store{DB: pool}, nil
}

func (s *Store) Migrate(ctx context.Context) error {
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(842676,2)"); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "CREATE TABLE IF NOT EXISTS schema_migration (name text PRIMARY KEY, digest text NOT NULL)"); err != nil {
		return err
	}
	entries, err := migrations.Files.ReadDir(".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		body, err := migrations.Files.ReadFile(entry.Name())
		if err != nil {
			return err
		}
		sum := sha256.Sum256(body)
		digest := hex.EncodeToString(sum[:])
		var existing string
		err = tx.QueryRow(ctx, "SELECT digest FROM schema_migration WHERE name=$1", entry.Name()).Scan(&existing)
		if err == nil {
			if digest != existing {
				return fmt.Errorf("migration %s checksum mismatch", entry.Name())
			}
			continue
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if _, err = tx.Exec(ctx, string(body)); err != nil {
			return fmt.Errorf("%s: %w", entry.Name(), err)
		}
		if _, err = tx.Exec(ctx, "INSERT INTO schema_migration VALUES ($1,$2)", entry.Name(), digest); err != nil {
			return err
		}
	}
	if os.Getenv("RECONCILE_GRANT_RUNTIME") == "1" {
		_, err = tx.Exec(ctx, `GRANT USAGE ON SCHEMA public TO reconcile_runtime;
   GRANT SELECT,INSERT ON ALL TABLES IN SCHEMA public TO reconcile_runtime;
   REVOKE INSERT ON schema_migration FROM reconcile_runtime;
   GRANT USAGE ON ALL SEQUENCES IN SCHEMA public TO reconcile_runtime;
   GRANT UPDATE ON audit_cursor,stage_allocation_guard,exception,job,app_user,close_period TO reconcile_runtime;
   GRANT UPDATE, DELETE ON login_session,import_preview,mapping_profile TO reconcile_runtime;`)
		if err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *Store) Ready(ctx context.Context) error {
	entries, err := migrations.Files.ReadDir(".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		body, err := migrations.Files.ReadFile(entry.Name())
		if err != nil {
			return err
		}
		sum := sha256.Sum256(body)
		var digest string
		if err := s.DB.QueryRow(ctx, "SELECT digest FROM schema_migration WHERE name=$1", entry.Name()).Scan(&digest); err != nil {
			return err
		}
		if digest != hex.EncodeToString(sum[:]) {
			return errors.New("migration checksum mismatch")
		}
	}
	var count int
	if err := s.DB.QueryRow(ctx, "SELECT count(*) FROM schema_migration").Scan(&count); err != nil {
		return err
	}
	if count != len(entries) {
		return errors.New("database schema version differs from application")
	}
	return nil
}

type Writer func(pgx.Tx) error

func (s *Store) Write(ctx context.Context, fn Writer) error {
	var last error
	for i := 0; i < 3; i++ {
		last = s.write(ctx, fn)
		var pgErr *pgconn.PgError
		if !errors.As(last, &pgErr) || (pgErr.Code != "40001" && pgErr.Code != "40P01") {
			return last
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(i+1) * 15 * time.Millisecond):
		}
	}
	return last
}

func (s *Store) write(ctx context.Context, fn Writer) error {
	tx, err := s.DB.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// The lock precedes every authority read and commit. Read committed gives
	// the next statement a fresh snapshot after a contending writer releases it.
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(842676,1)"); err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func Append(ctx context.Context, tx pgx.Tx, actor int64, action string, payload any) (int64, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return 0, err
	}
	event := audit.Event{Actor: actor, Action: action, Payload: body}
	if err := tx.QueryRow(ctx, `SELECT seq+1,head FROM audit_cursor WHERE singleton FOR UPDATE`).Scan(&event.Sequence, &event.Previous); err != nil {
		return 0, err
	}
	at := time.Now().UTC().Truncate(time.Microsecond)
	event.UnixMicro = at.UnixMicro()
	event.Hash = audit.Hash(event)
	if _, err := tx.Exec(ctx, `INSERT INTO audit_event VALUES($1,$2,NULLIF($3,0),$4,$5,$6,$7)`,
		event.Sequence, at, actor, action, event.Payload, event.Previous, event.Hash); err != nil {
		return 0, err
	}
	_, err = tx.Exec(ctx, `UPDATE audit_cursor SET seq=$1,head=$2 WHERE singleton`, event.Sequence, event.Hash)
	return event.Sequence, err
}

type Queryer interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

func JSONRows(ctx context.Context, q Queryer, query string, args ...any) ([]json.RawMessage, error) {
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]json.RawMessage, 0)
	for rows.Next() {
		var raw json.RawMessage
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		result = append(result, raw)
	}
	return result, rows.Err()
}

func (s *Store) Idempotent(ctx context.Context, actor int64, route, key string, body []byte, fn func(pgx.Tx) (any, error)) (json.RawMessage, error) {
	var result json.RawMessage
	digest := sha256.Sum256(body)
	err := s.Write(ctx, func(tx pgx.Tx) error {
		if key != "" {
			var prior []byte
			err := tx.QueryRow(ctx, `SELECT fingerprint,response FROM idempotency WHERE actor=$1 AND route=$2 AND key=$3`, actor, route, key).Scan(&prior, &result)
			if err == nil {
				if !bytes.Equal(prior, digest[:]) {
					return domain.ErrConflict
				}
				return nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		value, err := fn(tx)
		if err != nil {
			return err
		}
		result, err = json.Marshal(value)
		if err != nil {
			return err
		}
		if key == "" {
			return nil
		}
		_, err = tx.Exec(ctx, `INSERT INTO idempotency VALUES($1,$2,$3,$4,$5)`, actor, route, key, digest[:], result)
		return err
	})
	return result, err
}

func Head(ctx context.Context, q Queryer) (audit.Checkpoint, error) {
	var result audit.Checkpoint
	err := q.QueryRow(ctx, `SELECT seq,encode(head,'hex') FROM audit_cursor WHERE singleton`).Scan(&result.Sequence, &result.Hash)
	return result, err
}

func Events(ctx context.Context, q Queryer, cutoff int64) ([]audit.Event, error) {
	return readEvents(ctx, q, cutoff, 0)
}

func readEvents(ctx context.Context, q Queryer, cutoff int64, bundleBudget int) ([]audit.Event, error) {
	rows, err := q.Query(ctx, `SELECT seq,occurred_at,coalesce(actor,0),action,payload,previous,hash FROM audit_event WHERE seq<=$1 ORDER BY seq`, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []audit.Event{}
	used := 2 // JSON array delimiters
	for rows.Next() {
		var event audit.Event
		var at time.Time
		if err := rows.Scan(&event.Sequence, &at, &event.Actor, &event.Action, &event.Payload, &event.Previous, &event.Hash); err != nil {
			return nil, err
		}
		event.UnixMicro = at.UnixMicro()
		if bundleBudget > 0 {
			encoded, err := json.Marshal(event)
			if err != nil {
				return nil, err
			}
			used += len(encoded)
			if len(result) != 0 {
				used++ // separator
			}
			if used > bundleBudget {
				return nil, audit.ErrBundleLimit
			}
		}
		result = append(result, event)
	}
	return result, rows.Err()
}

// Capture the head first, then stream precisely that immutable prefix.
func verifyStoredChain(ctx context.Context, q Queryer, head audit.Checkpoint) error {
	rows, err := q.Query(ctx, `SELECT seq,occurred_at,coalesce(actor,0),action,payload,previous,hash FROM audit_event WHERE seq<=$1 ORDER BY seq`, head.Sequence)
	if err != nil {
		return err
	}
	defer rows.Close()
	var chain audit.Chain
	for rows.Next() {
		var e audit.Event
		var at time.Time
		if err = rows.Scan(&e.Sequence, &at, &e.Actor, &e.Action, &e.Payload, &e.Previous, &e.Hash); err != nil {
			return err
		}
		e.UnixMicro = at.UnixMicro()
		if err = chain.Add(e); err != nil {
			return err
		}
	}
	if rows.Err() != nil {
		return rows.Err()
	}
	return chain.Finish(head)
}
