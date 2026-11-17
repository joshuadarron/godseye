package ingestion

import (
	"context"
	"testing"
	"time"

	"github.com/joshuadarron/godseye/services/api/internal/db/dbtest"
	"github.com/joshuadarron/godseye/services/api/internal/models"
)

// persist logs database errors instead of returning them, so only reading the
// rows back shows whether the INSERT is well formed. Two entities cover the
// placeholder numbering across rows.
func TestConflictPersistStoresEveryField(t *testing.T) {
	pool := dbtest.NewPool(t)
	ctx := context.Background()

	uploaded := time.Date(2026, 11, 2, 3, 4, 5, 0, time.UTC)
	w := NewConflictWorker(pool, nil, "", "")
	w.persist(ctx, []models.ConflictEntity{
		{ID: "UKR1", Lat: 49.5, Lng: 31.25, EventDate: "2026-11-01", Timestamp: "1793588645", Fatalities: 3, Source: "first"},
		{ID: "SDN2", Lat: 15.5, Lng: 32.5, EventDate: "2026-11-01", Timestamp: "", Fatalities: 1, Source: "second"},
	})

	var lat, lng float64
	var fatalities int
	var source string
	var timestamp time.Time
	err := pool.QueryRow(ctx, `
		SELECT ST_Y(position::geometry), ST_X(position::geometry), fatalities, source, acled_timestamp
		FROM conflicts WHERE acled_id = 'UKR1'`,
	).Scan(&lat, &lng, &fatalities, &source, &timestamp)
	if err != nil {
		t.Fatalf("read back UKR1: %v", err)
	}
	if lat != 49.5 || lng != 31.25 || fatalities != 3 || source != "first" {
		t.Errorf("UKR1 = %v,%v fatalities %d source %q", lat, lng, fatalities, source)
	}
	if !timestamp.Equal(uploaded) {
		t.Errorf("UKR1 acled_timestamp = %v, want %v", timestamp.UTC(), uploaded)
	}

	// With no usable timestamp, the event date stands in.
	err = pool.QueryRow(ctx, "SELECT source, acled_timestamp FROM conflicts WHERE acled_id = 'SDN2'").Scan(&source, &timestamp)
	if err != nil {
		t.Fatalf("read back SDN2: %v", err)
	}
	if want := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC); source != "second" || !timestamp.Equal(want) {
		t.Errorf("SDN2 = %q at %v, want second at %v", source, timestamp.UTC(), want)
	}
}
