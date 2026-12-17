package ingestion

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// roundTripFunc answers a worker's HTTP requests without a network.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}

// fakeACLED serves the token and read endpoints and counts sign-ins.
type fakeACLED struct {
	t          *testing.T
	logins     int
	login      url.Values
	readURL    *url.URL
	validToken string
	events     string
}

func (f *fakeACLED) RoundTrip(r *http.Request) (*http.Response, error) {
	switch r.URL.Scheme + "://" + r.URL.Host + r.URL.Path {
	case "https://acleddata.com/oauth/token":
		f.logins++
		if err := r.ParseForm(); err != nil {
			f.t.Errorf("parse token form: %v", err)
		}
		f.login = r.PostForm
		return jsonResponse(200, `{"token_type":"Bearer","expires_in":86400,"access_token":"`+f.validToken+`"}`), nil
	case "https://acleddata.com/api/acled/read":
		f.readURL = r.URL
		if r.Header.Get("Authorization") != "Bearer "+f.validToken {
			return jsonResponse(401, `{}`), nil
		}
		return jsonResponse(200, f.events), nil
	}
	f.t.Errorf("unexpected request to %s", r.URL)
	return jsonResponse(404, ``), nil
}

func newFakeConflictWorker(fake *fakeACLED) *ConflictWorker {
	w := NewConflictWorker(nil, nil, "user@example.com", "p&ss=word")
	w.client = &http.Client{Transport: fake}
	return w
}

func TestConflictFetchSignsInAndParsesEvents(t *testing.T) {
	// The API documentation gives number types for these fields, and its older
	// responses sent strings, so both forms have to parse.
	fake := &fakeACLED{t: t, validToken: "token-1", events: `{"status":200,"data":[
		{"event_id_cnty":"UKR1","event_date":"2026-11-01","latitude":"49.5","longitude":"31.25","fatalities":"3","timestamp":"1793588645"},
		{"event_id_cnty":"SDN2","event_date":"2026-11-01","latitude":15.5,"longitude":32.5,"fatalities":1,"timestamp":1793588645}
	]}`}
	w := newFakeConflictWorker(fake)

	for range 2 {
		events, err := w.fetch(context.Background())
		if err != nil {
			t.Fatalf("fetch: %v", err)
		}
		if len(events) != 2 || events[0].ID != "UKR1" || events[1].ID != "SDN2" {
			t.Fatalf("events = %+v", events)
		}
		if e := events[1]; e.Lat != 15.5 || e.Lng != 32.5 || e.Fatalities != 1 || e.Timestamp != "1793588645" {
			t.Errorf("numeric event = %+v", e)
		}
	}

	if fake.logins != 1 {
		t.Errorf("signed in %d times, want the token reused", fake.logins)
	}
	if fake.login.Get("username") != "user@example.com" || fake.login.Get("password") != "p&ss=word" ||
		fake.login.Get("grant_type") != "password" || fake.login.Get("client_id") != "acled" {
		t.Errorf("login form = %v", fake.login)
	}
	if strings.Contains(fake.readURL.RawQuery, "example.com") || strings.Contains(fake.readURL.RawQuery, "word") {
		t.Errorf("credentials in query string: %s", fake.readURL.RawQuery)
	}
	if !strings.Contains(fake.readURL.Query().Get("event_date"), "|") {
		t.Errorf("event_date = %q, want a range", fake.readURL.Query().Get("event_date"))
	}
}

func TestConflictFetchSignsInAgainAfterRejectedToken(t *testing.T) {
	fake := &fakeACLED{t: t, validToken: "token-1", events: `{"status":200,"data":[]}`}
	w := newFakeConflictWorker(fake)
	if _, err := w.fetch(context.Background()); err != nil {
		t.Fatalf("first fetch: %v", err)
	}

	fake.validToken = "token-2"
	if _, err := w.fetch(context.Background()); err == nil {
		t.Fatal("fetch with a revoked token succeeded")
	}
	if _, err := w.fetch(context.Background()); err != nil {
		t.Errorf("fetch after the rejection: %v", err)
	}
}

func TestConflictFetchReportsErrorStatusInBody(t *testing.T) {
	fake := &fakeACLED{t: t, validToken: "token-1", events: `{"status":403,"data":[]}`}
	if _, err := newFakeConflictWorker(fake).fetch(context.Background()); err == nil {
		t.Error("a 403 in the response body was treated as an empty result")
	}
}
