// Package auth manages local credentials and opaque sessions.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/argon2"

	"github.com/orivstelq/payment-reconciliation-workbench/internal/domain"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/storage"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/storage/dbgen"
)

const Lifetime = 12 * time.Hour
const version = "argon2id-v19-m19456-t2-p1"

var usernamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{2,47}$`)

type User struct {
	ID       int64
	Username string
	Role     string
	CSRF     string `json:",omitempty"`
}
type Credentials struct {
	Username string
	Password string
	Name     string
	Role     string
}

func UserName(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

func ValidRole(role string) bool {
	switch role {
	case "administrator", "operator", "approver", "viewer":
		return true
	}
	return false
}

func allowed(password string) bool { return len(password) >= 14 && len(password) <= 256 }

func Token() string {
	var bytes [32]byte
	rand.Read(bytes[:])
	return base64.RawURLEncoding.EncodeToString(bytes[:])
}

func hashToken(token string) []byte { sum := sha256.Sum256([]byte(token)); return sum[:] }

func derive(password string, salt []byte) []byte {
	return argon2.IDKey([]byte(password), salt, 2, 19*1024, 1, 32)
}

func Encode(password string) (string, error) {
	if !allowed(password) {
		return "", errors.New("password must be between 14 and 256 bytes")
	}
	var salt [16]byte
	rand.Read(salt[:])
	b64 := base64.RawStdEncoding
	return version + "$" + b64.EncodeToString(salt[:]) + "$" + b64.EncodeToString(derive(password, salt[:])), nil
}

func verify(password, encoded string) bool {
	if !allowed(password) {
		return false
	}
	parts := strings.Split(encoded, "$")
	if len(parts) != 3 || parts[0] != version {
		derive(password, make([]byte, 16))
		return false
	}
	b64 := base64.RawStdEncoding
	salt, err1 := b64.DecodeString(parts[1])
	digest, err2 := b64.DecodeString(parts[2])
	if err1 != nil || err2 != nil || len(salt) != 16 || len(digest) != 32 {
		return false
	}
	return subtle.ConstantTimeCompare(derive(password, salt), digest) == 1
}

func Workspace(ctx context.Context, s *storage.Store) (string, error) {
	name, err := dbgen.New(s.DB).WorkspaceName(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return name, err
}

func Bootstrap(ctx context.Context, s *storage.Store, input Credentials) error {
	name := strings.TrimSpace(input.Name)
	login := UserName(input.Username)
	if name == "" || len(name) > 80 || !usernamePattern.MatchString(login) || !allowed(input.Password) {
		return domain.ErrInvalid
	}
	hash, err := Encode(input.Password)
	if err != nil {
		return err
	}
	return s.Write(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO organization VALUES(1,$1) ON CONFLICT DO NOTHING`, name)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return domain.ErrConflict
		}
		var id int64
		if err := tx.QueryRow(ctx, `INSERT INTO app_user(username,password_hash,role) VALUES($1,$2,'administrator') RETURNING id`, login, hash).Scan(&id); err != nil {
			return err
		}
		_, err = storage.Append(ctx, tx, id, "workspace.initialized", map[string]any{"user": id})
		return err
	})
}

func CreateUser(ctx context.Context, tx pgx.Tx, actor int64, input Credentials, hash string) (int64, error) {
	login := UserName(input.Username)
	if !usernamePattern.MatchString(login) || !ValidRole(input.Role) {
		return 0, domain.ErrInvalid
	}
	var id int64
	err := tx.QueryRow(ctx, `INSERT INTO app_user(username,password_hash,role) VALUES($1,$2,$3) RETURNING id`, login, hash, input.Role).Scan(&id)
	if err != nil {
		return 0, err
	}
	_, err = storage.Append(ctx, tx, actor, "access.user_created", map[string]any{"user": id, "role": input.Role})
	return id, err
}

func Login(ctx context.Context, s *storage.Store, input Credentials) (User, string, error) {
	var user User
	var encoded string
	err := s.DB.QueryRow(ctx, `SELECT id,username,role,password_hash FROM app_user WHERE username=$1 AND active`, UserName(input.Username)).Scan(&user.ID, &user.Username, &user.Role, &encoded)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return user, "", err
	}
	if !verify(input.Password, encoded) {
		return User{}, "", domain.ErrForbidden
	}
	token := Token()
	user.CSRF = Token()
	err = s.Write(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM login_session WHERE expires_at<=clock_timestamp()`); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO login_session SELECT $1,id,$3,clock_timestamp()+interval '12 hours' FROM app_user
    WHERE id=$2 AND active AND password_hash=$4 AND role=$5`, hashToken(token), user.ID, user.CSRF, encoded, user.Role)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return domain.ErrForbidden
		}
		_, err = storage.Append(ctx, tx, user.ID, "access.signed_in", map[string]any{"user": user.ID})
		return err
	})
	if err != nil {
		return User{}, "", err
	}
	return user, token, nil
}

func Current(ctx context.Context, s *storage.Store, token string) (User, error) {
	var user User
	if len(token) != 43 {
		return user, domain.ErrForbidden
	}
	err := s.DB.QueryRow(ctx, `SELECT u.id,u.username,u.role,s.csrf FROM login_session s JOIN app_user u ON u.id=s.user_id
  WHERE s.token_hash=$1 AND s.expires_at>clock_timestamp() AND u.active`, hashToken(token)).Scan(&user.ID, &user.Username, &user.Role, &user.CSRF)
	return user, err
}

func Logout(ctx context.Context, s *storage.Store, actor int64, token string) error {
	return s.Write(ctx, func(tx pgx.Tx) error {
		if err := dbgen.New(tx).ReleaseSession(ctx, hashToken(token)); err != nil {
			return err
		}
		_, err := storage.Append(ctx, tx, actor, "access.signed_out", map[string]any{"user": actor})
		return err
	})
}

func ChangeUser(ctx context.Context, tx pgx.Tx, actor, id int64, role string, active bool) error {
	if actor == id || !ValidRole(role) {
		return domain.ErrInvalid
	}
	tag, err := tx.Exec(ctx, `UPDATE app_user SET role=$2,active=$3 WHERE id=$1`, id, role, active)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return domain.ErrNotFound
	}
	if _, err := tx.Exec(ctx, `DELETE FROM login_session WHERE user_id=$1`, id); err != nil {
		return err
	}
	_, err = storage.Append(ctx, tx, actor, "access.user_updated", map[string]any{"user": id, "role": role, "active": active})
	return err
}
