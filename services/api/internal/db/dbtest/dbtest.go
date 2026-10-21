// Package dbtest gives tests a migrated, throwaway database.
package dbtest

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/joshuadarron/godseye/services/api/internal/db"
)

// NewPool creates a database on the server named by TEST_DATABASE_URL, runs the
// service's own migrations against it, and returns a pool connected to it. The
// database is dropped when the test ends. The test is skipped when
// TEST_DATABASE_URL is unset.
//
// A whole database, rather than a schema, keeps these tests away from the data
// in the one TEST_DATABASE_URL points at, and lets packages run in parallel.
func NewPool(t *testing.T) *pgxpool.Pool {
	t.Helper()

	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping database test")
	}

	ctx := context.Background()
	admin, err := pgxpool.New(ctx, base)
	if err != nil {
		t.Fatalf("connect to TEST_DATABASE_URL: %v", err)
	}
	t.Cleanup(admin.Close)

	name := fmt.Sprintf("godseye_test_%d", time.Now().UnixNano())
	// template0 has no sessions of its own, so parallel packages can copy it at
	// the same time.
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name+" TEMPLATE template0"); err != nil {
		t.Fatalf("create test database: %v", err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)"); err != nil {
			t.Errorf("drop test database: %v", err)
		}
	})

	dsn, err := url.Parse(base)
	if err != nil {
		t.Fatalf("parse TEST_DATABASE_URL: %v", err)
	}
	dsn.Path = "/" + name

	pool, err := pgxpool.New(ctx, dsn.String())
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(pool.Close)

	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("run migrations: %v", err)
	}
	return pool
}
