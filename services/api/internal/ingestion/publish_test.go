package ingestion

import (
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/joshuadarron/godseye/services/api/internal/db/dbtest"
)

// publishedDelta is one message a worker published.
type publishedDelta struct {
	Channel  string
	Layer    string `json:"layer"`
	Action   string `json:"action"`
	Entities []struct {
		ID string `json:"id"`
	} `json:"entities"`
}

// publishRecorder is a go-redis hook that records PUBLISH commands instead of
// sending them, so these tests need no Redis server. Set err to fail them.
type publishRecorder struct {
	t      *testing.T
	err    error
	deltas []publishedDelta
}

func newRecordingRedis(t *testing.T) (*redis.Client, *publishRecorder) {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{})
	t.Cleanup(func() { rdb.Close() })
	recorder := &publishRecorder{t: t}
	rdb.AddHook(recorder)
	return rdb, recorder
}

func (p *publishRecorder) DialHook(next redis.DialHook) redis.DialHook {
	return func(ctx context.Context, network, addr string) (net.Conn, error) { return next(ctx, network, addr) }
}

func (p *publishRecorder) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func (p *publishRecorder) ProcessHook(redis.ProcessHook) redis.ProcessHook {
	return func(_ context.Context, cmd redis.Cmder) error {
		if p.err != nil {
			cmd.SetErr(p.err)
			return p.err
		}
		args := cmd.Args()
		delta := publishedDelta{Channel: args[1].(string)}
		if err := json.Unmarshal(args[2].([]byte), &delta); err != nil {
			p.t.Errorf("decode published delta: %v", err)
		}
		p.deltas = append(p.deltas, delta)
		return nil
	}
}

func TestEvictedVesselsArePublishedAsRemoved(t *testing.T) {
	rdb, recorder := newRecordingRedis(t)
	w := NewVesselWorker(nil, rdb, "key")

	stale, fresh := &vesselState{updated: time.Now().Add(-time.Hour)}, &vesselState{updated: time.Now()}
	stale.ID, fresh.ID = "111", "222"
	w.vessels["111"], w.vessels["222"] = stale, fresh

	w.evictStale(context.Background())

	if _, kept := w.vessels["222"]; !kept || len(w.vessels) != 1 {
		t.Errorf("vessels after eviction = %v, want only 222", w.vessels)
	}
	if len(recorder.deltas) != 1 {
		t.Fatalf("published %d deltas, want 1", len(recorder.deltas))
	}
	d := recorder.deltas[0]
	if d.Channel != "channel:vessels" || d.Layer != "vessels" || d.Action != "remove" ||
		len(d.Entities) != 1 || d.Entities[0].ID != "111" {
		t.Errorf("published %+v, want a remove for vessel 111", d)
	}

	w.evictStale(context.Background())
	if len(recorder.deltas) != 1 {
		t.Error("published a delta with nothing to evict")
	}
}

func TestSatellitesDroppedFromCatalogueArePublishedAsRemoved(t *testing.T) {
	rdb, recorder := newRecordingRedis(t)
	status, body := 200, issTLE+`NOAA 19
1 33591U 09005A   24001.50000000  .00000100  00000-0  80000-4 0  9990
2 33591  99.0000 100.0000 0014000 100.0000 260.0000 14.12000000100000
`
	w := newFakeSatelliteWorker(&status, &body)
	w.pool, w.rdb = dbtest.NewPool(t), rdb

	w.refreshTLEs(context.Background())
	if len(w.sats) != 2 || len(recorder.deltas) != 0 {
		t.Fatalf("after the first fetch: %d satellites, %d deltas, want 2 and 0", len(w.sats), len(recorder.deltas))
	}

	body = issTLE
	w.refreshTLEs(context.Background())
	if len(recorder.deltas) != 1 {
		t.Fatalf("published %d deltas, want 1", len(recorder.deltas))
	}
	d := recorder.deltas[0]
	if d.Channel != "channel:satellites" || d.Action != "remove" || len(d.Entities) != 1 || d.Entities[0].ID != "33591" {
		t.Errorf("published %+v, want a remove for satellite 33591", d)
	}
}
