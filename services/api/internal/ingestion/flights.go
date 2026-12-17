package ingestion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/joshuadarron/godseye/services/api/internal/models"
)

const (
	openSkyURL      = "https://opensky-network.org/api/states/all"
	openSkyTokenURL = "https://auth.opensky-network.org/auth/realms/opensky-network/protocol/openid-connect/token"
	// A global states request costs 4 OpenSky credits. Registered accounts get
	// 4,000 a day and anonymous callers 400, so these intervals keep a full day
	// of polling inside each allowance.
	flightPollInterval          = 90 * time.Second
	flightAnonymousPollInterval = 15 * time.Minute

	flightRedisChannel = "channel:flights"
	maxBackoffDuration = 5 * time.Minute
	// Refresh the OAuth token 60 seconds before it expires to avoid mid-request expiry.
	tokenRefreshBuffer = 60 * time.Second
)

// FlightWorker polls the OpenSky Network API and publishes flight deltas.
type FlightWorker struct {
	pool         *pgxpool.Pool
	rdb          *redis.Client
	clientID     string
	clientSecret string
	client       *http.Client

	prev     map[string]models.FlightEntity
	failures int

	// OAuth2 token state.
	accessToken string
	tokenExpiry time.Time
}

// NewFlightWorker creates a new FlightWorker.
func NewFlightWorker(pool *pgxpool.Pool, rdb *redis.Client, clientID, clientSecret string) *FlightWorker {
	return &FlightWorker{
		pool:         pool,
		rdb:          rdb,
		clientID:     clientID,
		clientSecret: clientSecret,
		client:       NewHTTPClient(30 * time.Second),
		prev:         make(map[string]models.FlightEntity),
	}
}

func (w *FlightWorker) Name() string { return "flights" }

func (w *FlightWorker) Start(ctx context.Context) error {
	for {
		wait := w.tick(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
}

// rateLimitError reports that OpenSky refused a request for lack of credits.
type rateLimitError struct {
	// retryAfter is how long OpenSky asked us to wait, or 0 if it did not say.
	retryAfter time.Duration
}

func (e *rateLimitError) Error() string {
	return fmt.Sprintf("rate limited (429), retry after %v", e.retryAfter)
}

// nextPoll returns how long to wait after a fetch that ended with err, and
// keeps the count of consecutive failures.
func (w *FlightWorker) nextPoll(err error) time.Duration {
	interval := flightAnonymousPollInterval
	if w.accessToken != "" {
		interval = flightPollInterval
	}

	if err == nil {
		w.failures = 0
		return interval
	}

	w.failures++
	var limited *rateLimitError
	if errors.As(err, &limited) {
		if limited.retryAfter > 0 {
			return limited.retryAfter
		}
		return interval
	}
	return Backoff(w.failures, time.Second, maxBackoffDuration)
}

// tick fetches and publishes once, and returns the wait before the next tick.
func (w *FlightWorker) tick(ctx context.Context) time.Duration {
	entities, err := w.fetch(ctx)
	wait := w.nextPoll(err)
	if err != nil {
		slog.Error("flight fetch failed", "error", err, "failures", w.failures, "retry_in", wait)
		return wait
	}

	slog.Info("fetched flights", "count", len(entities), "next_poll_in", wait)

	// Build current state map.
	current := make(map[string]models.FlightEntity, len(entities))
	for _, e := range entities {
		current[e.ID] = e
	}

	// Compute upserts: new or changed entities.
	var upserts []models.FlightEntity
	for id, e := range current {
		old, existed := w.prev[id]
		if !existed || e.Lat != old.Lat || e.Lng != old.Lng || e.Altitude != old.Altitude || e.Heading != old.Heading {
			upserts = append(upserts, e)
		}
	}

	// Compute removals: entities in prev but not in current.
	var removeIDs []string
	for id := range w.prev {
		if _, ok := current[id]; !ok {
			removeIDs = append(removeIDs, id)
		}
	}

	// Publish upserts.
	published := true
	if len(upserts) > 0 {
		published = w.publish(ctx, "upsert", upserts)
	}

	// Publish removals.
	if len(removeIDs) > 0 {
		var removes []models.FlightEntity
		for _, id := range removeIDs {
			removes = append(removes, models.FlightEntity{ID: id})
		}
		published = w.publish(ctx, "remove", removes) && published
	}

	// After a failed publish, keep the old state so the next tick sends the same
	// changes again.
	if published {
		w.prev = current
	}

	// Persist to database.
	w.persist(ctx, entities)
	return wait
}

// openSkyResponse is the JSON structure returned by the OpenSky states/all endpoint.
type openSkyResponse struct {
	Time   int64           `json:"time"`
	States [][]interface{} `json:"states"`
}

// tokenResponse is the JSON returned by the OpenSky OAuth2 token endpoint.
type tokenResponse struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   int    `json:"expires_in"`
}

// refreshToken fetches a new OAuth2 bearer token using the client credentials flow.
func (w *FlightWorker) refreshToken(ctx context.Context) error {
	body := fmt.Sprintf("grant_type=client_credentials&client_id=%s&client_secret=%s", w.clientID, w.clientSecret)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, openSkyTokenURL, strings.NewReader(body))
	if err != nil {
		return fmt.Errorf("create token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := w.client.Do(req)
	if err != nil {
		return fmt.Errorf("token request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("token request failed (%d): %s", resp.StatusCode, string(respBody))
	}

	var tok tokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil {
		return fmt.Errorf("decode token response: %w", err)
	}

	w.accessToken = tok.AccessToken
	w.tokenExpiry = time.Now().Add(time.Duration(tok.ExpiresIn)*time.Second - tokenRefreshBuffer)
	slog.Info("opensky oauth token refreshed", "expires_in", tok.ExpiresIn)
	return nil
}

// ensureToken refreshes the OAuth2 token if it's expired or about to expire.
func (w *FlightWorker) ensureToken(ctx context.Context) error {
	if w.clientID == "" || w.clientSecret == "" {
		return nil // No credentials — use anonymous access.
	}
	if w.accessToken != "" && time.Now().Before(w.tokenExpiry) {
		return nil // Token is still valid.
	}
	return w.refreshToken(ctx)
}

func (w *FlightWorker) fetch(ctx context.Context) ([]models.FlightEntity, error) {
	// Ensure we have a valid OAuth2 token (if credentials are configured).
	if err := w.ensureToken(ctx); err != nil {
		slog.Warn("oauth token refresh failed, falling back to anonymous", "error", err)
		w.accessToken = ""
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, openSkyURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	if w.accessToken != "" {
		req.Header.Set("Authorization", "Bearer "+w.accessToken)
	}

	resp, err := w.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("http get: %w", err)
	}
	defer resp.Body.Close()

	// Drop a rejected token, so the next attempt requests a new one.
	if resp.StatusCode == http.StatusUnauthorized && w.accessToken != "" {
		w.accessToken = ""
		w.tokenExpiry = time.Time{}
		return nil, fmt.Errorf("bearer token rejected (401)")
	}

	if resp.StatusCode == http.StatusTooManyRequests {
		seconds, _ := strconv.Atoi(resp.Header.Get("X-Rate-Limit-Retry-After-Seconds"))
		return nil, &rateLimitError{retryAfter: time.Duration(seconds) * time.Second}
	}
	if resp.StatusCode >= 500 {
		return nil, fmt.Errorf("server error: %d", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status: %d", resp.StatusCode)
	}

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}

	var data openSkyResponse
	if err := json.Unmarshal(respBody, &data); err != nil {
		return nil, fmt.Errorf("unmarshal: %w", err)
	}

	entities := make([]models.FlightEntity, 0, len(data.States))
	for _, s := range data.States {
		e, ok := parseOpenSkyState(s)
		if ok {
			entities = append(entities, e)
		}
	}

	return entities, nil
}

// parseOpenSkyState converts an OpenSky state vector array into a FlightEntity.
// OpenSky array indices:
//
//	0: icao24, 1: callsign, 2: origin_country, 3: time_position,
//	4: last_contact, 5: longitude, 6: latitude, 7: baro_altitude,
//	8: on_ground, 9: velocity, 10: true_track (heading),
//	11: vertical_rate, 12: sensors, 13: geo_altitude, 14: squawk,
//	15: spi, 16: position_source
func parseOpenSkyState(s []interface{}) (models.FlightEntity, bool) {
	if len(s) < 17 {
		return models.FlightEntity{}, false
	}

	icao24, _ := s[0].(string)
	if icao24 == "" {
		return models.FlightEntity{}, false
	}

	// Longitude and latitude can be null if position is unknown.
	lng, lngOk := toFloat64(s[5])
	lat, latOk := toFloat64(s[6])
	if !lngOk || !latOk {
		return models.FlightEntity{}, false
	}

	callsign, _ := s[1].(string)
	originCountry, _ := s[2].(string)
	altitude, _ := toFloat64(s[7])
	onGround, _ := s[8].(bool)
	velocity, _ := toFloat64(s[9])
	heading, _ := toFloat64(s[10])

	verticalRate, _ := toFloat64(s[11])
	geoAltitude, _ := toFloat64(s[13])
	squawk, _ := s[14].(string)
	var category int
	if len(s) > 17 {
		cat, _ := toFloat64(s[17])
		category = int(cat)
	}

	source := "opensky"
	if src, _ := toFloat64(s[16]); src == 1 {
		source = "adsb"
	}

	return models.FlightEntity{
		ID:            icao24,
		Callsign:      strings.TrimSpace(callsign),
		OriginCountry: originCountry,
		Lat:           lat,
		Lng:           lng,
		Altitude:      altitude,
		Velocity:      velocity,
		Heading:       heading,
		OnGround:      onGround,
		Source:        source,
		VerticalRate:  verticalRate,
		GeoAltitude:   geoAltitude,
		Squawk:        squawk,
		Category:      category,
	}, true
}

func toFloat64(v interface{}) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case nil:
		return 0, false
	default:
		return 0, false
	}
}

// publish sends a delta and reports whether it succeeded.
func (w *FlightWorker) publish(ctx context.Context, action string, entities []models.FlightEntity) bool {
	anyEntities := make([]any, len(entities))
	for i, e := range entities {
		anyEntities[i] = e
	}

	if err := PublishDelta(ctx, w.rdb, flightRedisChannel, "flights", action, anyEntities); err != nil {
		LogPublishError("flights", err)
		return false
	}
	return true
}

func (w *FlightWorker) persist(ctx context.Context, entities []models.FlightEntity) {
	if len(entities) == 0 {
		return
	}

	// Build a batch INSERT with ST_SetSRID(ST_MakePoint(...)) so PostGIS
	// converts text coordinates to geography on the server side.
	// CopyFrom uses binary protocol which can't handle EWKT text strings.
	const batchSize = 1000
	now := time.Now()

	for start := 0; start < len(entities); start += batchSize {
		end := start + batchSize
		if end > len(entities) {
			end = len(entities)
		}
		batch := entities[start:end]

		var sb strings.Builder
		sb.WriteString("INSERT INTO flights (icao24, callsign, origin_country, position, altitude, velocity, heading, on_ground, source, recorded_at, vertical_rate, geo_altitude, squawk, category) VALUES ")

		args := make([]interface{}, 0, len(batch)*15)
		for i, e := range batch {
			if i > 0 {
				sb.WriteString(",")
			}
			p := i * 15
			fmt.Fprintf(&sb, "($%d,$%d,$%d,ST_SetSRID(ST_MakePoint($%d,$%d),4326)::geography,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d)",
				p+1, p+2, p+3, p+4, p+5, p+6, p+7, p+8, p+9, p+10, p+11, p+12, p+13, p+14, p+15)
			args = append(args, e.ID, e.Callsign, e.OriginCountry, e.Lng, e.Lat, e.Altitude, e.Velocity, e.Heading, e.OnGround, e.Source, now, e.VerticalRate, e.GeoAltitude, e.Squawk, e.Category)
		}

		_, err := w.pool.Exec(ctx, sb.String(), args...)
		if err != nil {
			slog.Error("flight persist error", "error", err)
		}
	}
}
