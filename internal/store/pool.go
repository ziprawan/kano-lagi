// Package store wraps the PostgreSQL connection pool and sqlc-generated queries.
// Every feature interacts with Postgres through *store.DB and its WithTx helper.
package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
)

// DB owns a single bounded pgxpool.Pool shared by application queries,
// whatsmeow's sqlstore, and goose migrations (via StdDB).
type DB struct {
	Pool    *pgxpool.Pool
	Queries *Queries
}

// Connect parses databaseURL, configures bounded pool limits, and verifies
// connectivity with a 10-second ping timeout.
func Connect(ctx context.Context, databaseURL string, maxConns int32) (*DB, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse database URL: %w", err)
	}
	if maxConns <= 0 {
		maxConns = 15
	}
	cfg.MaxConns = maxConns
	cfg.MinConns = min(2, maxConns)
	cfg.MaxConnLifetime = 30 * time.Minute
	cfg.MaxConnIdleTime = 5 * time.Minute

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create pgx pool: %w", err)
	}

	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}

	return &DB{
		Pool:    pool,
		Queries: New(pool),
	}, nil
}

// Close releases all pooled connections.
func (d *DB) Close() {
	if d != nil && d.Pool != nil {
		d.Pool.Close()
	}
}

// StdDB returns a database/sql.DB backed by the same pgxpool.Pool so libraries
// expecting *sql.DB (whatsmeow sqlstore, goose) do not open a second pool.
// Closing the returned *sql.DB only releases its wrapper; call DB.Close() to
// shut down the underlying pool.
func (d *DB) StdDB() *sql.DB {
	return stdlib.OpenDBFromPool(d.Pool)
}

// WithTx executes fn inside a PostgreSQL transaction, rolling back on error or
// panic and committing only when fn returns nil.
func (d *DB) WithTx(ctx context.Context, fn func(q *Queries) error) error {
	tx, err := d.Pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}

	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(context.Background())
		}
	}()

	if err := fn(d.Queries.WithTx(tx)); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit tx: %w", err)
	}
	committed = true
	return nil
}
