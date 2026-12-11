package auth

import (
	"context"
	"errors"
	"fmt"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/domain"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/storage"
	"net/url"
	"os"
	"testing"
	"time"
)

// The reset holds the same writer lock as issuance. Wait until login has
// verified its password and is waiting to commit, then finish the reset.
func TestPasswordResetFencesVerifiedLogin(t *testing.T) {
	source := os.Getenv("WORKBENCH_TEST_DATABASE")
	if source == "" {
		t.Skip("set WORKBENCH_TEST_DATABASE")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	owner, err := storage.Open(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.DB.Close()
	schema := fmt.Sprintf("session_test_%d", time.Now().UnixNano())
	if _, err = owner.DB.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, e := owner.DB.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); e != nil {
			t.Error(e)
		}
	}()
	u, err := url.Parse(source)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	q.Set("application_name", schema)
	u.RawQuery = q.Encode()
	s, err := storage.Open(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer s.DB.Close()
	if err = s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	pwd := Token()
	hash, err := Encode(pwd)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.DB.Exec(ctx, `INSERT INTO app_user(username,password_hash,role) VALUES('fixture',$1,'viewer')`, hash); err != nil {
		t.Fatal(err)
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(842676,1)`); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, token, e := Login(ctx, s, Credentials{Username: "fixture", Password: pwd})
		if token != "" {
			e = errors.New("a stale login returned a token")
		}
		done <- e
	}()
	for {
		var waiting bool
		if err = owner.DB.QueryRow(ctx, `SELECT exists(SELECT 1 FROM pg_stat_activity WHERE application_name=$1 AND wait_event='advisory')`, schema).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case e := <-done:
			t.Fatalf("login returned before reset completed: %v", e)
		case <-time.After(10 * time.Millisecond):
		}
	}
	replacement, err := Encode(Token())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE app_user SET password_hash=$1 WHERE username='fixture'`, replacement); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = <-done; !errors.Is(err, domain.ErrForbidden) {
		t.Fatal(err)
	}
	var issued int
	if err = s.DB.QueryRow(ctx, `SELECT count(*) FROM login_session`).Scan(&issued); err != nil || issued != 0 {
		t.Fatal(issued, err)
	}
}
