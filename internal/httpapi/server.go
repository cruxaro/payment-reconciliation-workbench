package httpapi

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/orivstelq/payment-reconciliation-workbench/internal/audit"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/auth"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/domain"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/ingestion"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/money"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/storage"
)

type Config struct {
	Origin         string
	Assets         string
	SecureCookies  bool
	MaxUpload      int64
	MaxRows        int
	BootstrapToken string
}

type Server struct {
	store          *storage.Store
	cfg            Config
	log            *slog.Logger
	limiter        limit
	uploads        chan struct{}
	investigations chan struct{}
}

type limit struct {
	mu       sync.Mutex
	attempts map[string]bucket
}
type bucket struct {
	count   int
	expires time.Time
}

func (l *limit) take(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if len(l.attempts) > 2048 {
		for k, v := range l.attempts {
			if !v.expires.After(now) {
				delete(l.attempts, k)
			}
		}
		if len(l.attempts) > 2048 {
			return false
		}
	}
	entry := l.attempts[key]
	if !entry.expires.After(now) {
		entry = bucket{expires: now.Add(2 * time.Minute)}
	}
	if entry.count >= 12 {
		return false
	}
	entry.count++
	l.attempts[key] = entry
	return true
}

func New(store *storage.Store, cfg Config, log *slog.Logger) http.Handler {
	s := &Server{store: store, cfg: cfg, log: log, limiter: limit{attempts: make(map[string]bucket)}, uploads: make(chan struct{}, 2), investigations: make(chan struct{}, 2)}
	m := http.NewServeMux()
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { send(w, 200, map[string]string{"status": "ok"}) })
	m.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if s.store.Ready(ctx) != nil {
			failure(w, 503, "not_ready", "Database schema is unavailable")
			return
		}
		send(w, 200, map[string]string{"status": "ready"})
	})
	m.HandleFunc("GET /api/v1/session", s.session)
	m.HandleFunc("POST /api/v1/bootstrap", s.bootstrap)
	m.HandleFunc("POST /api/v1/login", s.login)
	m.HandleFunc("POST /api/v1/logout", s.protected(s.logout))
	m.HandleFunc("POST /api/v1/imports/preview", s.protected(s.preview))
	m.HandleFunc("DELETE /api/v1/imports/preview/{token}", s.protected(s.cancelPreview))
	m.HandleFunc("POST /api/v1/replay", s.protected(s.replay))
	m.HandleFunc("GET /api/v1/overview", s.protected(s.overview))
	m.HandleFunc("GET /api/v1/periods/{id}/verify", s.protected(s.checkPeriod))
	m.HandleFunc("GET /api/v1/operations", s.protected(s.operations))
	m.HandleFunc("GET /api/v1/audit/verify", s.protected(s.verify))
	m.HandleFunc("GET /api/v1/journal/export", s.protected(s.journal))
	m.HandleFunc("GET /api/v1/evidence-bundles/{id}", s.protected(s.bundle))
	m.HandleFunc("GET /api/v1/{resource}", s.protected(s.list))
	m.HandleFunc("GET /api/v1/{resource}/{id}", s.protected(s.detail))
	m.HandleFunc("POST /api/v1/{resource}", s.protected(s.mutation))
	m.HandleFunc("POST /api/v1/{resource}/{id}/{action}", s.protected(s.mutation))
	assets := http.FileServer(http.Dir(cfg.Assets))
	m.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			failure(w, 404, "not_found", "Route not found")
			return
		}
		if r.URL.Path != "/" && !strings.HasPrefix(r.URL.Path, "/assets/") && r.URL.Path != "/favicon.svg" {
			failure(w, 404, "not_found", "Route not found")
			return
		}
		if r.URL.Path == "/" {
			if _, err := os.Stat(path.Join(cfg.Assets, "index.html")); err != nil {
				failure(w, 503, "assets_unavailable", "Build the web application first")
				return
			}
		}
		assets.ServeHTTP(w, r)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		id := auth.Token()[:16]
		w.Header().Set("X-Request-Id", id)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		m.ServeHTTP(w, r)
		if strings.HasPrefix(r.URL.Path, "/api/") {
			log.Info("request completed", "request", id, "method", r.Method, "route", r.Pattern, "duration_ms", time.Since(started).Milliseconds())
		}
	})
}

func send(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func failure(w http.ResponseWriter, status int, code, message string) {
	send(w, status, map[string]any{"error": map[string]string{"code": code, "message": message, "request_id": w.Header().Get("X-Request-Id")}})
}

func (s *Server) report(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrInvalid):
		failure(w, 400, "invalid_request", "Check the required values and formats")
	case errors.Is(err, domain.ErrForbidden):
		failure(w, 403, "forbidden", "This action requires a different workspace role or an independent approver")
	case errors.Is(err, pgx.ErrNoRows), errors.Is(err, domain.ErrNotFound):
		failure(w, 404, "not_found", "Record not found")
	case errors.Is(err, domain.ErrConflict):
		failure(w, 409, "conflict", err.Error())
	case errors.Is(err, audit.ErrBundleLimit):
		failure(w, 413, "bundle_limit", err.Error())
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		failure(w, 408, "expired", "The operation exceeded its processing time")
	default:
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			switch pgErr.Code {
			case "23505":
				failure(w, 409, "conflict", "Record or decision already exists")
				return
			case "23503", "23514", "22P02":
				failure(w, 409, "invalid_state", "The request violates an account, amount, or financial state constraint")
				return
			}
			s.log.Error("database request failed", "request", w.Header().Get("X-Request-Id"), "sql_state", pgErr.Code)
		} else {
			s.log.Error("request failed", "request", w.Header().Get("X-Request-Id"))
		}
		failure(w, 500, "internal", "The request could not be completed")
	}
}

func decode(body []byte, v any) error {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if decoder.Decode(v) != nil || decoder.Decode(new(any)) != io.EOF {
		return domain.ErrInvalid
	}
	return nil
}

func readJSON(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		return nil, domain.ErrInvalid
	}
	defer r.Body.Close()
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 128<<10))
	if err != nil {
		return nil, domain.ErrInvalid
	}
	return body, nil
}

func request[T any](w http.ResponseWriter, r *http.Request) (T, error) {
	var input T
	data, err := readJSON(w, r)
	if err == nil {
		err = decode(data, &input)
	}
	return input, err
}

func (s *Server) sameOrigin(r *http.Request) bool {
	return s.cfg.Origin != "" && r.Header.Get("Origin") == s.cfg.Origin
}

func getToken(r *http.Request) string {
	cookie, err := r.Cookie("workbench_session")
	if err != nil {
		return ""
	}
	return cookie.Value
}

type Handler func(http.ResponseWriter, *http.Request, auth.User)

func (s *Server) protected(next Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, err := auth.Current(r.Context(), s.store, getToken(r))
		if errors.Is(err, domain.ErrForbidden) || errors.Is(err, pgx.ErrNoRows) {
			failure(w, 401, "unauthenticated", "Sign in to continue")
			return
		}
		if err != nil {
			s.report(w, err)
			return
		}
		if r.Method != "GET" && (!s.sameOrigin(r) || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-CSRF-Token")), []byte(user.CSRF)) != 1) {
			failure(w, 403, "csrf", "Reload your session before retrying this action")
			return
		}
		next(w, r, user)
	}
}

type sessionState struct {
	Name               string
	NeedsSetup         bool
	RequiresSetupToken bool
	User               *auth.User
}

func (s *Server) session(w http.ResponseWriter, r *http.Request) {
	name, err := auth.Workspace(r.Context(), s.store)
	if err != nil {
		s.report(w, err)
		return
	}
	result := sessionState{Name: name, NeedsSetup: name == "", RequiresSetupToken: s.cfg.BootstrapToken != ""}
	if raw := getToken(r); raw != "" {
		user, err := auth.Current(r.Context(), s.store, raw)
		if err == nil {
			result.User = &user
		} else if !errors.Is(err, domain.ErrForbidden) && !errors.Is(err, pgx.ErrNoRows) {
			s.report(w, err)
			return
		}
	}
	send(w, 200, result)
}

func (s *Server) permitLogin(w http.ResponseWriter, r *http.Request) bool {
	if !s.sameOrigin(r) {
		failure(w, 403, "origin", "Open the workbench at its configured URL")
		return false
	}
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	if !s.limiter.take(ip) {
		w.Header().Set("Retry-After", "120")
		failure(w, 429, "rate_limited", "Too many sign-in attempts. Try again after two minutes.")
		return false
	}
	return true
}

func (s *Server) bootstrap(w http.ResponseWriter, r *http.Request) {
	if !s.permitLogin(w, r) {
		return
	}
	if s.cfg.BootstrapToken != "" && subtle.ConstantTimeCompare([]byte(s.cfg.BootstrapToken), []byte(r.Header.Get("X-Bootstrap-Token"))) != 1 {
		failure(w, 403, "bootstrap_token", "Provide the configured workspace setup token")
		return
	}
	input, err := request[auth.Credentials](w, r)
	if err == nil {
		err = auth.Bootstrap(r.Context(), s.store, input)
	}
	if err != nil {
		s.report(w, err)
		return
	}
	send(w, 201, map[string]bool{"created": true})
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	if !s.permitLogin(w, r) {
		return
	}
	input, err := request[auth.Credentials](w, r)
	if err != nil {
		s.report(w, err)
		return
	}
	if !s.limiter.take("user:" + auth.UserName(input.Username)) {
		failure(w, 429, "rate_limited", "Too many sign-in attempts. Try again after two minutes.")
		return
	}
	user, token, err := auth.Login(r.Context(), s.store, input)
	if errors.Is(err, domain.ErrForbidden) {
		s.log.Warn("authentication failed", "request", w.Header().Get("X-Request-Id"))
		failure(w, 401, "invalid_credentials", "Username or password is incorrect")
		return
	}
	if err != nil {
		s.report(w, err)
		return
	}
	s.cookie(w, token, int(auth.Lifetime.Seconds()))
	send(w, 200, user)
}

func (s *Server) cookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: "workbench_session", Value: value, Path: "/", HttpOnly: true, Secure: s.cfg.SecureCookies,
		SameSite: http.SameSiteStrictMode, MaxAge: maxAge})
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request, u auth.User) {
	if err := auth.Logout(r.Context(), s.store, u.ID, getToken(r)); err != nil {
		s.report(w, err)
		return
	}
	s.cookie(w, "", -1)
	send(w, 200, map[string]bool{"signed_out": true})
}

func operator(u auth.User) bool { return u.Role == "operator" || u.Role == "administrator" }

func (s *Server) preview(w http.ResponseWriter, r *http.Request, u auth.User) {
	if !operator(u) {
		s.report(w, domain.ErrForbidden)
		return
	}
	select {
	case s.uploads <- struct{}{}:
		defer func() { <-s.uploads }()
	default:
		failure(w, 429, "upload_busy", "The workbench is processing other previews")
		return
	}
	account, err := positive(r.URL.Query().Get("account"))
	if err != nil {
		s.report(w, err)
		return
	}
	opts := ingestion.Profile{Format: r.URL.Query().Get("format")}
	if value := r.URL.Query().Get("options"); value != "" {
		if err := decode([]byte(value), &opts); err != nil {
			s.report(w, err)
			return
		}
	}
	if opts.Format != r.URL.Query().Get("format") {
		s.report(w, domain.ErrInvalid)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	var kind string
	err = s.store.DB.QueryRow(ctx, `SELECT kind,source_ref FROM account WHERE id=$1`, account).Scan(&kind, &opts.AccountRef)
	if err != nil {
		s.report(w, err)
		return
	}
	if ingestion.AccountType(opts.Format) != kind {
		s.report(w, domain.ErrInvalid)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxUpload+ingestion.MaxStripeSummaryBytes+(64<<10))
	reader, err := r.MultipartReader()
	if err != nil {
		failure(w, 400, "invalid_report", "Choose a CSV or XML report")
		return
	}
	part, err := reader.NextPart()
	if err != nil || part.FormName() != "file" || part.FileName() == "" {
		failure(w, 400, "invalid_report", "A single file is required")
		return
	}
	bounded := &io.LimitedReader{R: part, N: s.cfg.MaxUpload + 1}
	items := make([]domain.Evidence, 0)
	result, err := ingestion.Parse(bounded, opts, s.cfg.MaxRows, func(item domain.Evidence) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		items = append(items, item)
		return nil
	})
	if bounded.N == 0 {
		failure(w, 413, "size_limit", "This report exceeds the upload size limit")
		return
	}
	if err != nil {
		failure(w, 400, "invalid_report", err.Error())
		return
	}
	part.Close()
	control, err := reader.NextPart()
	from, to := r.URL.Query().Get("control_from"), r.URL.Query().Get("control_to")
	if err == nil {
		if opts.Format != "stripe_itemized" || control.FormName() != "summary" || control.FileName() == "" {
			failure(w, 400, "invalid_report", "Expected an optional Stripe summary after the itemized report")
			return
		}
		result.StripeControl, err = ingestion.CompareStripeSummary(control, items, result, account, from, to)
		if err != nil {
			failure(w, 400, "invalid_report", "Invalid Stripe summary or reporting interval")
			return
		}
		if _, err = reader.NextPart(); !errors.Is(err, io.EOF) {
			failure(w, 400, "invalid_report", "Unexpected additional upload")
			return
		}
	} else if !errors.Is(err, io.EOF) || from != "" || to != "" {
		failure(w, 400, "invalid_report", "Reporting controls require a Stripe summary file")
		return
	}
	var existing int64
	err = s.store.DB.QueryRow(ctx, `SELECT id FROM import_batch WHERE account_id=$1 AND digest=$2`, account, result.Digest).Scan(&existing)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		s.report(w, err)
		return
	}
	token := auth.Token()
	if err := s.store.Stage(ctx, token, u.ID, account, opts.Format, result, items); err != nil {
		s.report(w, err)
		return
	}
	send(w, 200, map[string]any{"Token": token, "DuplicateID": existing, "Report": result})
}

func (s *Server) cancelPreview(w http.ResponseWriter, r *http.Request, u auth.User) {
	if !operator(u) {
		s.report(w, domain.ErrForbidden)
		return
	}
	if _, err := s.store.DB.Exec(r.Context(), `DELETE FROM import_preview WHERE user_id=$1 AND token=$2`, u.ID, r.PathValue("token")); err != nil {
		s.report(w, err)
		return
	}
	send(w, 200, map[string]bool{"cancelled": true})
}

func positive(raw string) (int64, error) {
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 {
		return 0, domain.ErrInvalid
	}
	return n, nil
}
func (s *Server) list(w http.ResponseWriter, r *http.Request, u auth.User) {
	resource := r.PathValue("resource")
	if resource == "users" && u.Role != "administrator" {
		s.report(w, domain.ErrForbidden)
		return
	}
	q := r.URL.Query()
	opt := storage.ListOptions{Limit: 50, Query: q.Get("q"), Status: q.Get("status"), Currency: q.Get("currency")}
	for key := range q {
		if key != "q" && key != "status" && key != "currency" && key != "after" && key != "account" && key != "relationship" && key != "limit" {
			s.report(w, domain.ErrInvalid)
			return
		}
	}
	if len(opt.Query) > 100 || len(opt.Status) > 24 {
		s.report(w, domain.ErrInvalid)
		return
	}
	for key, target := range map[string]*int64{"after": &opt.After, "account": &opt.Account, "relationship": &opt.Relationship} {
		if raw := q.Get(key); raw != "" {
			n, err := positive(raw)
			if err != nil {
				s.report(w, err)
				return
			}
			*target = n
		}
	}
	if raw := q.Get("limit"); raw != "" {
		n, err := positive(raw)
		if err != nil || n > 100 {
			s.report(w, domain.ErrInvalid)
			return
		}
		opt.Limit = int(n)
	}
	if opt.Currency != "" {
		if _, ok := money.Exponent(opt.Currency); !ok {
			s.report(w, domain.ErrInvalid)
			return
		}
	}
	rows, err := s.store.List(r.Context(), resource, opt)
	if err != nil {
		s.report(w, err)
		return
	}
	send(w, 200, map[string]any{"Items": rows, "More": len(rows) == opt.Limit})
}

func (s *Server) detail(w http.ResponseWriter, r *http.Request, u auth.User) {
	resource := r.PathValue("resource")
	if resource == "users" && u.Role != "administrator" {
		s.report(w, domain.ErrForbidden)
		return
	}
	id, err := positive(r.PathValue("id"))
	if err != nil {
		s.report(w, err)
		return
	}
	data, err := s.store.Detail(r.Context(), resource, id)
	if err != nil {
		s.report(w, err)
		return
	}
	send(w, 200, data)
}

func (s *Server) mutation(w http.ResponseWriter, r *http.Request, u auth.User) {
	resource, action := r.PathValue("resource"), r.PathValue("action")
	admin := u.Role == "administrator"
	allowed := operator(u)
	switch resource {
	case "users", "entities", "accounts", "relationships", "rules", "fee-schedules", "mapping-profiles":
		allowed = admin
	case "approvals":
		if action == "decide" {
			allowed = u.Role == "approver"
		}
	case "periods":
		if action == "close" {
			allowed = u.Role == "approver"
		}
	}
	if !allowed {
		s.report(w, domain.ErrForbidden)
		return
	}
	var id int64
	var err error
	if raw := r.PathValue("id"); raw != "" {
		id, err = positive(raw)
	}
	if err != nil {
		s.report(w, err)
		return
	}
	body, err := readJSON(w, r)
	if err != nil {
		s.report(w, err)
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if len(key) > 100 {
		s.report(w, domain.ErrInvalid)
		return
	}
	ctx := r.Context()
	// Derive password hashes before taking the shared financial write lock.
	var userInput auth.Credentials
	var hash string
	if resource == "users" && action == "" {
		// Never persist a fast hash of a request containing a password. The unique
		// username prevents a retry from creating a second identity.
		key = ""
		if err = decode(body, &userInput); err == nil {
			hash, err = auth.Encode(userInput.Password)
		}
		if err != nil {
			failure(w, 400, "invalid_credentials", "Use a unique username and a password of 14 to 256 bytes")
			return
		}
	}
	result, err := s.store.Idempotent(ctx, u.ID, r.URL.Path, key, body, func(tx pgx.Tx) (any, error) {
		var liveRole string
		err = tx.QueryRow(ctx, `SELECT u.role FROM app_user u JOIN login_session s ON s.user_id=u.id WHERE u.id=$1 AND u.active AND s.csrf=$2 AND s.expires_at>clock_timestamp()`, u.ID, u.CSRF).Scan(&liveRole)
		if err != nil || liveRole != u.Role {
			return nil, domain.ErrForbidden
		}
		created := func(id int64, err error) (any, error) { return map[string]int64{"ID": id}, err }
		ok := map[string]bool{"OK": true}
		switch resource + ":" + action {
		case "entities:", "accounts:", "relationships:", "rules:", "fee-schedules:", "mapping-profiles:":
			var input storage.Configuration
			if err := decode(body, &input); err != nil {
				return nil, err
			}
			return created(storage.Configure(ctx, tx, u.ID, resource, input))
		case "users:":
			return created(auth.CreateUser(ctx, tx, u.ID, userInput, hash))
		case "users:update":
			var input struct {
				Role   string
				Active bool
			}
			if err := decode(body, &input); err != nil {
				return nil, err
			}
			return ok, auth.ChangeUser(ctx, tx, u.ID, id, input.Role, input.Active)
		case "imports:":
			var input struct{ Token string }
			if err := decode(body, &input); err != nil {
				return nil, err
			}
			return storage.Confirm(ctx, tx, u.ID, input.Token)
		case "runs:", "periods:":
			var input storage.RunInput
			if err := decode(body, &input); err != nil {
				return nil, err
			}
			if resource == "runs" {
				return created(storage.Queue(ctx, tx, u.ID, input))
			}
			return created(storage.NewPeriod(ctx, tx, u.ID, input))
		case "runs:cancel":
			return ok, storage.CancelJob(ctx, tx, u.ID, id)
		case "exceptions:investigate":
			var input storage.ExceptionChange
			if err := decode(body, &input); err != nil {
				return nil, err
			}
			return ok, storage.Investigate(ctx, tx, u.ID, id, input)
		case "approvals:":
			var input storage.ProposalInput
			if err := decode(body, &input); err != nil {
				return nil, err
			}
			return created(storage.Propose(ctx, tx, u.ID, input))
		case "approvals:decide":
			var input storage.Decision
			if err := decode(body, &input); err != nil {
				return nil, err
			}
			return ok, storage.Decide(ctx, tx, u.ID, id, input)
		case "periods:prepare":
			return storage.PreparePeriod(ctx, tx, u.ID, id)
		case "periods:close":
			return storage.ClosePeriod(ctx, tx, u.ID, id)
		default:
			return nil, domain.ErrNotFound
		}
	})
	if err != nil {
		s.report(w, err)
		return
	}
	send(w, 200, result)
}

func (s *Server) replay(w http.ResponseWriter, r *http.Request, u auth.User) {
	select {
	case s.investigations <- struct{}{}:
		defer func() { <-s.investigations }()
	default:
		failure(w, 429, "busy", "Two investigations are already running")
		return
	}
	input, err := request[storage.RunInput](w, r)
	if err != nil {
		s.report(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()
	result, err := s.store.Compare(ctx, input)
	if err != nil {
		s.report(w, err)
		return
	}
	send(w, 200, result)
}

func (s *Server) verify(w http.ResponseWriter, r *http.Request, u auth.User) {
	select {
	case s.investigations <- struct{}{}:
		defer func() { <-s.investigations }()
	default:
		failure(w, 429, "busy", "Two investigations are already running")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()
	result, err := storage.AuditCheck(ctx, s.store)
	if err != nil {
		s.report(w, err)
		return
	}
	send(w, 200, result)
}

func (s *Server) bundle(w http.ResponseWriter, r *http.Request, u auth.User) {
	select {
	case s.investigations <- struct{}{}:
		defer func() { <-s.investigations }()
	default:
		failure(w, 429, "busy", "Two investigations are already running")
		return
	}
	id, err := positive(r.PathValue("id"))
	if err != nil {
		s.report(w, err)
		return
	}
	data, err := s.store.EvidenceBundle(r.Context(), id)
	if err != nil {
		s.report(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=close-evidence-%d.zip", id))
	w.Write(data)
}

func (s *Server) journal(w http.ResponseWriter, r *http.Request, u auth.User) {
	rows, err := s.store.DB.Query(r.Context(), `SELECT j.id,j.currency,j.debit,j.credit,j.units,a.occurred_at
  FROM journal j JOIN audit_event a ON a.seq=j.audit_seq ORDER BY j.id`)
	if err != nil {
		s.report(w, err)
		return
	}
	defer rows.Close()
	var buf bytes.Buffer
	out := csv.NewWriter(&buf)
	out.Write([]string{"journal_id", "currency", "account", "direction", "minor_units", "posted_at"})
	for rows.Next() {
		var id, units int64
		var currency, debit, credit string
		var timeAt time.Time
		if err := rows.Scan(&id, &currency, &debit, &credit, &units, &timeAt); err != nil {
			s.report(w, err)
			return
		}
		for i, account := range []string{debit, credit} {
			out.Write([]string{strconv.FormatInt(id, 10), currency, csvField(account), []string{"debit", "credit"}[i], strconv.FormatInt(units, 10), timeAt.UTC().Format(time.RFC3339Nano)})
		}
		if buf.Len() > 32<<20 {
			failure(w, 413, "export_limit", "Journal export exceeds the supported size")
			return
		}
	}
	if err := rows.Err(); err != nil {
		s.report(w, err)
		return
	}
	out.Flush()
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", "attachment; filename=adjustment-journal.csv")
	w.Write(buf.Bytes())
}

func csvField(s string) string {
	if len(s) > 0 && strings.ContainsRune("=+-@\t\r\n", rune(s[0])) {
		return "'" + s
	}
	return s
}

func (s *Server) overview(w http.ResponseWriter, r *http.Request, u auth.User) {
	var totals json.RawMessage
	err := s.store.DB.QueryRow(r.Context(), `SELECT jsonb_build_object(
  'accounts',(SELECT count(*) FROM account),'imports',(SELECT count(*) FROM import_batch),
  'evidence',(SELECT count(*) FROM evidence),'exceptions',(SELECT count(*) FROM exception WHERE status<>'resolved'),
  'active_jobs',(SELECT count(*) FROM job WHERE state IN ('queued','running')),
  'pending_approvals',(SELECT count(*) FROM proposal p WHERE NOT EXISTS(SELECT 1 FROM approval a WHERE a.proposal_id=p.id)),
  'closed_periods',(SELECT count(*) FROM close_period WHERE state='closed'))`).Scan(&totals)
	if err != nil {
		s.report(w, err)
		return
	}
	rows, err := storage.JSONRows(r.Context(), s.store.DB, `SELECT jsonb_build_object('id',r.id,'label',r.label,'currency',r.currency,'kind',r.kind,
  'open_exceptions',(SELECT count(*) FROM exception x WHERE x.relationship_id=r.id AND x.status<>'resolved'),
  'matches',(SELECT count(*) FROM match_group g WHERE g.relationship_id=r.id AND NOT EXISTS(SELECT 1 FROM match_reversal v WHERE v.match_id=g.id)),
  'verified_units',(SELECT coalesce(sum(a.units),0)::text FROM allocation a WHERE a.relationship_id=r.id AND a.side='right'
    AND NOT EXISTS(SELECT 1 FROM match_reversal v WHERE v.match_id=a.match_id)),
  'last_run',(SELECT j.created_at FROM job j WHERE j.relationship_id=r.id AND j.state='succeeded' ORDER BY id DESC LIMIT 1))
  FROM relationship r ORDER BY id LIMIT 100`)
	if err != nil {
		s.report(w, err)
		return
	}
	send(w, 200, map[string]any{"Totals": totals, "Partitions": rows})
}

func (s *Server) operations(w http.ResponseWriter, r *http.Request, u auth.User) {
	var metrics json.RawMessage
	err := s.store.DB.QueryRow(r.Context(), `SELECT jsonb_build_object('database','ready',
  'queued',(SELECT count(*) FROM job WHERE state='queued'),
  'leased',(SELECT count(*) FROM job WHERE state='running' AND lease_until>clock_timestamp()),
  'expired',(SELECT count(*) FROM job WHERE state='running' AND lease_until<=clock_timestamp()),
  'retries',(SELECT coalesce(sum(greatest(attempt-1,0)),0) FROM job),
  'failed',(SELECT count(*) FROM job WHERE state='failed'),
  'imports',(SELECT count(*) FROM import_batch),
  'quarantined',(SELECT count(*) FROM evidence WHERE quarantined))`).Scan(&metrics)
	if err != nil {
		s.report(w, err)
		return
	}
	send(w, 200, metrics)
}

func (s *Server) checkPeriod(w http.ResponseWriter, r *http.Request, u auth.User) {
	id, err := positive(r.PathValue("id"))
	if err != nil {
		s.report(w, err)
		return
	}
	result, _, err := storage.CheckPeriod(r.Context(), s.store.DB, id)
	if err != nil {
		s.report(w, err)
		return
	}
	send(w, 200, result)
}
