package broadcast

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"nhooyr.io/websocket"
)

// connect opens a real WebSocket to a server that runs both client pumps.
func connect(t *testing.T, b *Broadcaster) *websocket.Conn {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		c := NewClient(conn, b)
		b.Register(c)
		go c.WritePump(r.Context())
		c.ReadPump(r.Context())
	}))
	t.Cleanup(srv.Close)

	conn, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	conn.SetReadLimit(1 << 24)
	t.Cleanup(func() { conn.CloseNow() })
	return conn
}

// readIDs reads messages until it has n entities, and returns "layer/id" for
// each in sorted order.
func readIDs(t *testing.T, conn *websocket.Conn, n int) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var ids []string
	for len(ids) < n {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read after %v: %v", ids, err)
		}
		var envelope deltaEnvelope
		if err := json.Unmarshal(data, &envelope); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if envelope.Action != "upsert" {
			t.Errorf("action = %q, want upsert", envelope.Action)
		}
		for _, id := range entityIDs(t, data) {
			ids = append(ids, envelope.Layer+"/"+id)
		}
	}
	slices.Sort(ids)
	return ids
}

func TestNewClientReceivesCurrentState(t *testing.T) {
	b := newTestBroadcaster()
	b.handle("channel:flights", []byte(`{"layer":"flights","action":"upsert","entities":[{"id":"a","lat":1,"lng":1},{"id":"gone","lat":2,"lng":2}]}`))
	b.handle("channel:flights", []byte(`{"layer":"flights","action":"remove","entities":[{"id":"gone"}]}`))
	b.handle("channel:conflicts", []byte(`{"layer":"conflicts","action":"upsert","entities":[{"id":"c","lat":3,"lng":3}]}`))
	b.handle("channel:events", []byte(`{"layer":"events","action":"upsert","entities":[{"id":"e","lat":4,"lng":4}]}`))

	got := readIDs(t, connect(t, b), 3)
	if want := []string{"conflicts/c", "events/e", "flights/a"}; !slices.Equal(got, want) {
		t.Errorf("snapshot = %v, want %v", got, want)
	}
}

func TestViewportChangeSendsFlightsNowInView(t *testing.T) {
	b := newTestBroadcaster()
	b.handle("channel:flights", []byte(`{"layer":"flights","action":"upsert","entities":[{"id":"north","lat":50,"lng":10},{"id":"south","lat":-50,"lng":10}]}`))
	b.handle("channel:conflicts", []byte(`{"layer":"conflicts","action":"upsert","entities":[{"id":"c","lat":3,"lng":3}]}`))
	conn := connect(t, b)
	readIDs(t, conn, 3)

	viewport := `{"type":"viewport","bounds":{"west":0,"south":40,"east":20,"north":60}}`
	if err := conn.Write(context.Background(), websocket.MessageText, []byte(viewport)); err != nil {
		t.Fatalf("send viewport: %v", err)
	}
	// Conflicts are not filtered by viewport, so they are not sent again.
	if got := readIDs(t, conn, 1); !slices.Equal(got, []string{"flights/north"}) {
		t.Errorf("after the viewport change = %v, want flights/north", got)
	}
}

// A snapshot can hold more messages than the send buffer has slots, so it must
// not go through that buffer, where it would mark the client as slow.
func TestLargeSnapshotDoesNotDropTheClient(t *testing.T) {
	b := newTestBroadcaster()
	const total = snapshotBatchSize*70 + 1
	entities := make([]string, total)
	for i := range entities {
		entities[i] = fmt.Sprintf(`{"id":"%d","lat":1,"lng":1}`, i)
	}
	b.handle("channel:flights", []byte(`{"layer":"flights","action":"upsert","entities":[`+strings.Join(entities, ",")+`]}`))

	if got := readIDs(t, connect(t, b), total); len(slices.Compact(got)) != total {
		t.Errorf("received %d distinct flights, want %d", len(got), total)
	}
}
