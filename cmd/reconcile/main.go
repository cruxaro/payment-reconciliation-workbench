package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/orivstelq/payment-reconciliation-workbench/internal/audit"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/auth"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/httpapi"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/scenario"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/storage"
)

var version = "0.1.0-dev"

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], log); err != nil {
		log.Error("command failed", "message", err.Error())
		os.Exit(1)
	}
}

func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func positiveEnv(key string, fallback int64) (int64, error) {
	value, err := strconv.ParseInt(env(key, strconv.FormatInt(fallback, 10)), 10, 64)
	if err != nil || value < 1 {
		return 0, fmt.Errorf("%s must be a positive integer", key)
	}
	return value, nil
}

func run(ctx context.Context, args []string, log *slog.Logger) error {
	command := "serve"
	if len(args) > 0 {
		command = args[0]
		args = args[1:]
	}
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	switch command {
	case "help", "-h", "--help":
		fmt.Println("reconcile <serve|worker|migrate|doctor|generate|verify|recover-admin|version>")
		return nil
	case "version":
		fmt.Println(version)
		return nil
	case "generate":
		var options scenario.Options
		flags.Uint64Var(&options.Seed, "seed", 42, "dataset seed")
		flags.IntVar(&options.Days, "days", 30, "number of days")
		flags.IntVar(&options.Transactions, "transactions-per-day", 100, "captures per currency per day")
		flags.StringVar(&options.Directory, "output", "./scenario", "new output directory")
		if err := flags.Parse(args); err != nil {
			return err
		}
		return scenario.Generate(options)
	case "verify":
		checkpoint := flags.String("checkpoint", "", "externally retained SHA-256 checkpoint")
		if err := flags.Parse(args); err != nil {
			return err
		}
		if flags.NArg() != 1 {
			return errors.New("usage: reconcile verify [--checkpoint HASH] bundle.zip")
		}
		file, err := os.Open(flags.Arg(0))
		if err != nil {
			return err
		}
		defer file.Close()
		stat, err := file.Stat()
		if err != nil {
			return err
		}
		head, err := audit.VerifyBundle(file, stat.Size(), *checkpoint)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(head)
	case "migrate", "doctor", "serve", "worker", "recover-admin":
	default:
		return fmt.Errorf("unknown command %q", command)
	}

	dsn := env("DATABASE_URL", "")
	if dsn == "" {
		return errors.New("DATABASE_URL is required")
	}
	initCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	store, err := storage.Open(initCtx, dsn)
	if err != nil {
		return errors.New("database connection failed")
	}
	defer store.DB.Close()
	if command == "migrate" {
		return store.Migrate(initCtx)
	}
	if err := store.Ready(initCtx); err != nil {
		return fmt.Errorf("database is not ready: %w", err)
	}
	switch command {
	case "doctor":
		return json.NewEncoder(os.Stdout).Encode(map[string]any{"database": "ready", "migrations": "compatible", "version": version})
	case "worker":
		store.Work(ctx, log)
		return nil
	case "recover-admin":
		username := flags.String("username", "", "administrator username")
		if err := flags.Parse(args); err != nil {
			return err
		}
		if *username == "" {
			return errors.New("administrator username is required")
		}
		read := bufio.NewScanner(os.Stdin)
		read.Buffer(make([]byte, 256), 512)
		if !read.Scan() {
			return errors.New("read a new password from standard input")
		}
		hash, err := auth.Encode(strings.TrimSuffix(read.Text(), "\r"))
		if err != nil {
			return err
		}
		return store.Write(ctx, func(tx pgx.Tx) error {
			var actor int64
			err := tx.QueryRow(ctx, `UPDATE app_user SET password_hash=$2,active=true WHERE username=$1 AND role='administrator' RETURNING id`, auth.UserName(*username), hash).Scan(&actor)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM login_session WHERE user_id=$1`, actor); err != nil {
				return err
			}
			_, err = storage.Append(ctx, tx, actor, "access.admin_recovered", map[string]any{"user": actor})
			return err
		})
	}
	addr := env("RECONCILE_BIND", "127.0.0.1:8074")
	origin := env("RECONCILE_ORIGIN", "http://127.0.0.1:8074")
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Host == "" || parsed.Path != "" || parsed.RawQuery != "" || parsed.User != nil || parsed.Fragment != "" || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return errors.New("RECONCILE_ORIGIN must be a single HTTP(S) origin without a path")
	}
	host := parsed.Hostname()
	bootstrapToken := env("RECONCILE_SETUP_TOKEN", "")
	local := host == "localhost" || net.ParseIP(host).IsLoopback()
	if !local && (parsed.Scheme != "https" || len(bootstrapToken) < 24) {
		return errors.New("network deployments require HTTPS and a setup token of at least 24 bytes")
	}
	maxUpload, err := positiveEnv("RECONCILE_MAX_UPLOAD", 16<<20)
	if err != nil || maxUpload > 64<<20 {
		return errors.New("RECONCILE_MAX_UPLOAD must be between 1 and 67108864")
	}
	maxRows, err := positiveEnv("RECONCILE_MAX_ROWS", 50000)
	if err != nil || maxRows > 200000 {
		return errors.New("RECONCILE_MAX_ROWS must be between 1 and 200000")
	}
	config := httpapi.Config{Origin: origin, Assets: env("RECONCILE_ASSETS", "web/dist"), SecureCookies: parsed.Scheme == "https",
		MaxUpload: maxUpload, MaxRows: int(maxRows), BootstrapToken: bootstrapToken}
	server := &http.Server{Addr: addr, Handler: httpapi.New(store, config, log), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 55 * time.Second, WriteTimeout: 65 * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 32 << 10}
	stopped := make(chan struct{})
	if os.Getenv("RECONCILE_EXTERNAL_WORKER") != "1" {
		go func() { defer close(stopped); store.Work(ctx, log) }()
	} else {
		close(stopped)
	}
	go func() {
		<-ctx.Done()
		grace, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		_ = server.Shutdown(grace)
	}()
	log.Info("workbench ready", "origin", origin)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-stopped
	return nil
}
