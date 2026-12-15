package ingestion

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/joshuadarron/godseye/services/api/internal/db/dbtest"
)

// newFakeFlightWorker answers token requests with a valid token and state
// requests with the given function.
func newFakeFlightWorker(clientID string, states roundTripFunc) *FlightWorker {
	w := NewFlightWorker(nil, nil, clientID, clientID)
	w.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() == openSkyTokenURL {
			return jsonResponse(200, `{"access_token":"token","expires_in":1800}`), nil
		}
		return states(r)
	})}
	return w
}

func TestFlightPollStaysWithinDailyCredits(t *testing.T) {
	cases := []struct {
		name     string
		clientID string
		credits  int
	}{
		{"anonymous", "", 400},
		{"registered", "id", 4000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newFakeFlightWorker(tc.clientID, func(*http.Request) (*http.Response, error) {
				return jsonResponse(200, `{"time":1,"states":[]}`), nil
			})
			_, err := w.fetch(context.Background())
			if err != nil {
				t.Fatalf("fetch: %v", err)
			}

			const creditsPerGlobalRequest = 4
			perDay := int(24*time.Hour/w.nextPoll(nil)) * creditsPerGlobalRequest
			if perDay > tc.credits {
				t.Errorf("a day of polling costs %d credits, over the limit of %d", perDay, tc.credits)
			}
		})
	}
}

func TestFlightPollObeysRetryAfter(t *testing.T) {
	w := newFakeFlightWorker("id", func(*http.Request) (*http.Response, error) {
		resp := jsonResponse(429, ``)
		resp.Header.Set("X-Rate-Limit-Retry-After-Seconds", "36000")
		return resp, nil
	})

	_, err := w.fetch(context.Background())
	var limited *rateLimitError
	if !errors.As(err, &limited) {
		t.Fatalf("fetch error = %v, want a rateLimitError", err)
	}
	if got := w.nextPoll(err); got != 10*time.Hour {
		t.Errorf("next poll in %v, want 10h", got)
	}
}

func TestFlightPollWithoutRetryAfterWaitsAFullInterval(t *testing.T) {
	w := newFakeFlightWorker("id", func(*http.Request) (*http.Response, error) {
		return jsonResponse(429, ``), nil
	})
	_, err := w.fetch(context.Background())
	if got := w.nextPoll(err); got != flightPollInterval {
		t.Errorf("next poll in %v, want %v", got, flightPollInterval)
	}
}

func TestFlightPollBacksOffOnOtherErrors(t *testing.T) {
	w := NewFlightWorker(nil, nil, "", "")
	for range 20 {
		if got := w.nextPoll(errors.New("connection reset")); got <= 0 || got > maxBackoffDuration {
			t.Fatalf("next poll in %v, want between 0 and %v", got, maxBackoffDuration)
		}
	}
	if w.failures != 20 {
		t.Errorf("failures = %d, want 20", w.failures)
	}
	w.nextPoll(nil)
	if w.failures != 0 {
		t.Errorf("failures = %d after a success, want 0", w.failures)
	}
}

// A rejected token used to be retried at once and without limit.
func TestFlightFetchSendsARejectedTokenOnce(t *testing.T) {
	requests := 0
	w := newFakeFlightWorker("id", func(*http.Request) (*http.Response, error) {
		requests++
		if requests > 5 {
			return nil, errors.New("still retrying")
		}
		return jsonResponse(401, ``), nil
	})
	if _, err := w.fetch(context.Background()); err == nil {
		t.Fatal("fetch with a rejected token succeeded")
	}
	if requests != 1 {
		t.Errorf("sent %d requests, want 1", requests)
	}
	if w.accessToken != "" {
		t.Error("the rejected token was kept")
	}
}

func TestFlightChangesAreSentAgainAfterAFailedPublish(t *testing.T) {
	rdb, recorder := newRecordingRedis(t)
	w := newFakeFlightWorker("id", func(*http.Request) (*http.Response, error) {
		return jsonResponse(200, `{"time":1,"states":[
			["abc123","TEST1","Nowhere",1,1,10.0,50.0,1000,false,200,90,0,null,1000,null,false,0]]}`), nil
	})
	w.pool, w.rdb = dbtest.NewPool(t), rdb

	recorder.err = errors.New("redis is down")
	w.tick(context.Background())
	recorder.err = nil
	w.tick(context.Background())
	w.tick(context.Background())

	if len(recorder.deltas) != 1 {
		t.Fatalf("published %d deltas, want 1 after Redis came back", len(recorder.deltas))
	}
	if d := recorder.deltas[0]; d.Action != "upsert" || len(d.Entities) != 1 || d.Entities[0].ID != "abc123" {
		t.Errorf("published %+v, want an upsert of abc123", d)
	}
}
