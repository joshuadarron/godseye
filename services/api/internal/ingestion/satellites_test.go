package ingestion

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/joshuadarron/godseye/services/api/internal/db/dbtest"
)

const issTLE = `ISS (ZARYA)
1 25544U 98067A   08264.51782528 -.00002182  00000-0 -11606-4 0  2927
2 25544  51.6416 247.4627 0006703 130.5360 325.0288 15.72125391563537
`

// newFakeSatelliteWorker answers TLE requests with the given status and body,
// which the test can change between calls.
func newFakeSatelliteWorker(status *int, body *string) *SatelliteWorker {
	w := NewSatelliteWorker(nil, nil)
	w.client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return jsonResponse(*status, *body), nil
	})}
	return w
}

func TestTLERefreshRetriesSoonAfterFailure(t *testing.T) {
	status, body := 503, ""
	w := newFakeSatelliteWorker(&status, &body)

	// The first retry comes within minutes, and later ones back off without
	// ever reaching the daily interval.
	if wait := w.refreshTLEs(context.Background()); wait <= 0 || wait > 5*time.Minute {
		t.Errorf("first retry in %v, want within 5m", wait)
	}
	for range 20 {
		if wait := w.refreshTLEs(context.Background()); wait <= 0 || wait > maxTLEBackoff {
			t.Fatalf("retry in %v, want at most %v", wait, maxTLEBackoff)
		}
	}
}

func TestTLERefreshKeepsCatalogueWhenResponseIsEmpty(t *testing.T) {
	pool := dbtest.NewPool(t)
	status, body := 200, issTLE
	w := newFakeSatelliteWorker(&status, &body)
	w.pool = pool

	if wait := w.refreshTLEs(context.Background()); wait != tleRefreshInterval {
		t.Errorf("next refresh in %v after a success, want %v", wait, tleRefreshInterval)
	}
	if len(w.sats) != 1 {
		t.Fatalf("loaded %d satellites, want 1", len(w.sats))
	}

	body = "<html>Service notice</html>\n"
	if wait := w.refreshTLEs(context.Background()); wait > maxTLEBackoff {
		t.Errorf("next refresh in %v after an empty catalogue, want a retry", wait)
	}
	if len(w.sats) != 1 {
		t.Errorf("an empty response left %d satellites, want the earlier 1", len(w.sats))
	}
}
