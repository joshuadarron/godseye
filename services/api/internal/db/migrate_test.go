package db_test

import (
	"context"
	"testing"

	"github.com/joshuadarron/godseye/services/api/internal/db"
	"github.com/joshuadarron/godseye/services/api/internal/db/dbtest"
)

// TestMigrateBuildsEveryHypertable fails on a Postgres image that lacks either
// PostGIS or TimescaleDB, which is what a fresh clone gets from docker-compose.
func TestMigrateBuildsEveryHypertable(t *testing.T) {
	pool := dbtest.NewPool(t)
	ctx := context.Background()

	for _, table := range []string{"flights", "satellite_tles", "vessels", "earthquakes", "conflicts"} {
		var isHypertable bool
		err := pool.QueryRow(ctx,
			"SELECT EXISTS(SELECT 1 FROM timescaledb_information.hypertables WHERE hypertable_name = $1)",
			table,
		).Scan(&isHypertable)
		if err != nil {
			t.Fatalf("look up %s: %v", table, err)
		}
		if !isHypertable {
			t.Errorf("%s is not a hypertable after migrating", table)
		}
	}

	if err := db.Migrate(ctx, pool); err != nil {
		t.Errorf("second Migrate: %v", err)
	}
}
