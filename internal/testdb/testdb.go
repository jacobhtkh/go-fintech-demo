// Package testdb starts a throwaway PostgreSQL 16 container for integration
// tests and applies migrations/001_init.sql, so `go test` needs no manual setup.
// It is imported only from _test.go files.
//
// One container is shared by every test in a package's test binary:
//
//	func TestMain(m *testing.M) { os.Exit(testdb.Run(m)) }
//
// and each test gets a pool to an emptied database with testdb.New(t).
package testdb

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
)

// shared is the pool for this test binary, set by Run and handed out by New.
var shared *pgxpool.Pool

// migrationPath returns the absolute path to 001_init.sql. It is resolved
// relative to this source file, not the working directory, because `go test`
// runs each package from its own folder (internal/ledger, internal/webhook...).
func migrationPath() string {
	_, file, _, _ := runtime.Caller(0) // .../internal/testdb/testdb.go
	return filepath.Join(filepath.Dir(file), "..", "..", "migrations", "001_init.sql")
}

// start runs postgres:16-alpine with the migration applied. It returns a
// connection string and a stop function that removes the container.
func start(ctx context.Context) (connString string, stop func(), err error) {
	container, err := postgres.Run(ctx, "postgres:16-alpine",
		postgres.WithDatabase("ledger"),
		postgres.WithUsername("ledger"),
		postgres.WithPassword("ledger"),
		postgres.WithInitScripts(migrationPath()),
		postgres.BasicWaitStrategies(), // ready only after init scripts finish
	)
	stop = func() { _ = testcontainers.TerminateContainer(container) } // nil-safe
	if err != nil {
		stop() // Run can fail with a half-started container: remove it
		return "", nil, fmt.Errorf("start postgres container: %w", err)
	}
	connString, err = container.ConnectionString(ctx, "sslmode=disable", "search_path=ledger_demo")
	if err != nil {
		stop()
		return "", nil, fmt.Errorf("postgres connection string: %w", err)
	}
	return connString, stop, nil
}

// Run starts one container for the whole test binary, runs the tests, then
// closes the pool and removes the container. Call it from TestMain.
func Run(m *testing.M) int {
	ctx := context.Background()
	connString, stop, err := start(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, "testdb:", err)
		return 1
	}
	defer stop()

	shared, err = pgxpool.New(ctx, connString)
	if err != nil {
		fmt.Fprintln(os.Stderr, "testdb: create pool:", err)
		return 1
	}
	defer shared.Close() // defers run LIFO: pool closes before the container stops

	if err := shared.Ping(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "testdb: ping postgres:", err)
		return 1
	}
	return m.Run()
}

// resetSQL returns the database to its just-migrated state: every table empty
// except the four seeded FUNDING accounts, whose balances go back to zero.
// (pgx runs multiple statements in one Exec when there are no arguments.)
const resetSQL = `
TRUNCATE transfers, ledger_entries, idempotency_keys, webhook_endpoints, webhook_events;
DELETE FROM accounts WHERE type = 'CUSTOMER';
UPDATE accounts SET balance = 0;`

// New resets the database and returns the shared pool, so each test starts
// from a clean, migrated state. Tests sharing it must not use t.Parallel.
func New(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if shared == nil {
		t.Fatal("testdb: call os.Exit(testdb.Run(m)) from this package's TestMain")
	}
	if _, err := shared.Exec(context.Background(), resetSQL); err != nil {
		t.Fatalf("testdb: reset database: %v", err)
	}
	return shared
}
