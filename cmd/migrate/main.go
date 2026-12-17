// Command migrate runs embedded goose SQL migrations against PostgreSQL.
// Usage: migrate <up|down|status|create <name>|reset --yes>
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/pressly/goose/v3"

	"kano/db/migrations"
	"kano/internal/platform"
	"kano/internal/store"
)

// Arbitrary fixed advisory lock key so concurrent container startups cannot
// race while applying migrations.
const migrationLockKey int64 = 842910441

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "migrate: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	cmd := "up"
	if len(args) > 0 {
		cmd = args[0]
	}

	switch cmd {
	case "up", "down", "status", "create", "reset":
	default:
		return fmt.Errorf("perintah tidak dikenal %q (gunakan: up, down, status, create <nama>, reset --yes)", cmd)
	}

	// Handle `create` before loading .env or opening a DB connection so creating
	// a migration file works completely offline.
	if cmd == "create" {
		if len(args) < 2 || args[1] == "" {
			return errors.New("penggunaan: migrate create <nama>")
		}
		if err := os.MkdirAll("db/migrations", 0o755); err != nil {
			return fmt.Errorf("buat direktori db/migrations: %w", err)
		}
		return goose.Create(nil, "db/migrations", args[1], "sql")
	}

	if cmd == "reset" {
		confirmed := false
		for _, a := range args[1:] {
			if a == "--yes" {
				confirmed = true
			}
		}
		if !confirmed {
			return errors.New("reset akan menjalankan semua migrasi Down; tambahkan --yes untuk konfirmasi")
		}
	}

	cfg, err := platform.LoadConfig()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	db, err := store.Connect(ctx, cfg.DatabaseURL, 2)
	if err != nil {
		return err
	}
	defer db.Close()

	sqldb := db.StdDB()
	defer sqldb.Close()

	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("postgres"); err != nil {
		return fmt.Errorf("set goose dialect: %w", err)
	}

	if cmd == "status" {
		return goose.StatusContext(ctx, sqldb, ".")
	}

	return withAdvisoryLock(ctx, sqldb, func() error {
		switch cmd {
		case "up":
			return goose.UpContext(ctx, sqldb, ".")
		case "down":
			return goose.DownContext(ctx, sqldb, ".")
		case "reset":
			return goose.ResetContext(ctx, sqldb, ".")
		default:
			return nil
		}
	})
}

func withAdvisoryLock(ctx context.Context, sqldb *sql.DB, fn func() error) error {
	conn, err := sqldb.Conn(ctx)
	if err != nil {
		return fmt.Errorf("ambil koneksi lock migrasi: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_lock($1)", migrationLockKey); err != nil {
		return fmt.Errorf("pg_advisory_lock: %w", err)
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = conn.ExecContext(unlockCtx, "SELECT pg_advisory_unlock($1)", migrationLockKey)
	}()

	return fn()
}
