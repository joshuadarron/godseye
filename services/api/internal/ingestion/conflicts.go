package ingestion

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/joshuadarron/godseye/services/api/internal/models"
)

const (
	acledReadURL           = "https://acleddata.com/api/acled/read"
	acledTokenURL          = "https://acleddata.com/oauth/token"
	conflictPollInterval   = 15 * time.Minute
	conflictRedisChannel   = "channel:conflicts"
)

// acledResponse is the top-level response from the ACLED API.
type acledResponse struct {
	Status int         `json:"status"`
	Data   []acledEvent `json:"data"`
}

type acledEvent struct {
	EventID      string      `json:"event_id_cnty"`
	EventDate    string      `json:"event_date"`
	EventType    string      `json:"event_type"`
	SubEventType string      `json:"sub_event_type"`
	Actor1       string      `json:"actor1"`
	Actor2       string      `json:"actor2"`
	Country      string      `json:"country"`
	Admin1       string      `json:"admin1"`
	Location     string      `json:"location"`
	Latitude     looseString `json:"latitude"`
	Longitude    looseString `json:"longitude"`
	Fatalities   looseString `json:"fatalities"`
	Notes        string      `json:"notes"`
	Source       string      `json:"source"`
	Timestamp    looseString `json:"timestamp"`
}

// looseString holds a JSON string or number as text. ACLED documents these
// fields as numbers but has also sent them as strings.
type looseString string

// UnmarshalJSON accepts a string, a number or null.
func (s *looseString) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err == nil {
		*s = looseString(text)
		return nil
	}
	var number json.Number
	if err := json.Unmarshal(data, &number); err != nil {
		return err
	}
	*s = looseString(number.String())
	return nil
}

// ConflictWorker polls the ACLED API and publishes armed conflict events.
type ConflictWorker struct {
	pool     *pgxpool.Pool
	rdb      *redis.Client
	client   *http.Client
	username string
	password string
	prev     map[string]models.ConflictEntity
	failures int

	// OAuth2 token state.
	accessToken string
	tokenExpiry time.Time
}

// NewConflictWorker creates a new ConflictWorker. The username and password are
// those of a myACLED account; without both, the worker is disabled.
func NewConflictWorker(pool *pgxpool.Pool, rdb *redis.Client, username, password string) *ConflictWorker {
	return &ConflictWorker{
		pool:     pool,
		rdb:      rdb,
		client:   NewHTTPClient(30 * time.Second),
		username: username,
		password: password,
		prev:     make(map[string]models.ConflictEntity),
	}
}

func (w *ConflictWorker) Name() string { return "conflicts" }

func (w *ConflictWorker) Start(ctx context.Context) error {
	if w.username == "" || w.password == "" {
		slog.Warn("ACLED username or password not set — conflicts worker disabled")
		<-ctx.Done()
		return nil
	}

	ticker := time.NewTicker(conflictPollInterval)
	defer ticker.Stop()

	// Fetch immediately on start, then every tick.
	w.tick(ctx)

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			w.tick(ctx)
		}
	}
}

func (w *ConflictWorker) tick(ctx context.Context) {
	var entities []models.ConflictEntity
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		entities, err = w.fetch(ctx)
		if err == nil {
			break
		}
		w.failures++
		backoff := Backoff(w.failures, time.Second, 30*time.Second)
		slog.Error("conflict fetch failed", "error", err, "failures", w.failures, "attempt", attempt+1, "backoff", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
	}
	if err != nil {
		return
	}

	w.failures = 0
	slog.Info("fetched conflicts", "count", len(entities))

	// Build current state map.
	current := make(map[string]models.ConflictEntity, len(entities))
	for _, e := range entities {
		current[e.ID] = e
	}

	// Compute removals.
	var removes []models.ConflictEntity
	for id := range w.prev {
		if _, ok := current[id]; !ok {
			removes = append(removes, models.ConflictEntity{ID: id})
		}
	}

	w.prev = current

	// Publish ALL entities on every tick (static events, same as earthquakes).
	if len(entities) > 0 {
		anyEntities := make([]any, len(entities))
		for i, e := range entities {
			anyEntities[i] = e
		}
		if err := PublishDelta(ctx, w.rdb, conflictRedisChannel, "conflicts", "upsert", anyEntities); err != nil {
			LogPublishError("conflicts", err)
		}
	}

	if len(removes) > 0 {
		anyEntities := make([]any, len(removes))
		for i, e := range removes {
			anyEntities[i] = e
		}
		if err := PublishDelta(ctx, w.rdb, conflictRedisChannel, "conflicts", "remove", anyEntities); err != nil {
			LogPublishError("conflicts", err)
		}
	}

	w.persist(ctx, entities)
}

// ensureToken signs in to ACLED unless the current access token is still valid.
func (w *ConflictWorker) ensureToken(ctx context.Context) error {
	if w.accessToken != "" && time.Now().Before(w.tokenExpiry) {
		return nil
	}

	form := url.Values{
		"username":   {w.username},
		"password":   {w.password},
		"grant_type": {"password"},
		"client_id":  {"acled"},
		"scope":      {"authenticated"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, acledTokenURL, strings.NewReader(form.Encode()))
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
		return fmt.Errorf("token request failed: %d", resp.StatusCode)
	}

	var tok tokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil {
		return fmt.Errorf("decode token response: %w", err)
	}
	if tok.AccessToken == "" {
		return fmt.Errorf("token response has no access token")
	}

	w.accessToken = tok.AccessToken
	w.tokenExpiry = time.Now().Add(time.Duration(tok.ExpiresIn)*time.Second - tokenRefreshBuffer)
	return nil
}

func (w *ConflictWorker) fetch(ctx context.Context) ([]models.ConflictEntity, error) {
	if err := w.ensureToken(ctx); err != nil {
		return nil, err
	}

	// Query last 7 days of events.
	now := time.Now().UTC()
	startDate := now.AddDate(0, 0, -7).Format("2006-01-02")
	endDate := now.Format("2006-01-02")

	query := url.Values{
		"_format":          {"json"},
		"event_date":       {startDate + "|" + endDate},
		"event_date_where": {"BETWEEN"},
		"limit":            {"5000"},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, acledReadURL+"?"+query.Encode(), nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+w.accessToken)

	resp, err := w.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("http get: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		// Sign in again on the next attempt.
		w.accessToken = ""
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, fmt.Errorf("rate limited (429)")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status: %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}

	var acledResp acledResponse
	if err := json.Unmarshal(body, &acledResp); err != nil {
		return nil, fmt.Errorf("unmarshal: %w", err)
	}
	if acledResp.Status != http.StatusOK {
		return nil, fmt.Errorf("unexpected status in response body: %d", acledResp.Status)
	}

	entities := make([]models.ConflictEntity, 0, len(acledResp.Data))
	for _, ev := range acledResp.Data {
		lat, err := strconv.ParseFloat(string(ev.Latitude), 64)
		if err != nil || lat < -90 || lat > 90 {
			continue
		}
		lng, err := strconv.ParseFloat(string(ev.Longitude), 64)
		if err != nil || lng < -180 || lng > 180 {
			continue
		}

		fatalities, _ := strconv.Atoi(string(ev.Fatalities))

		entities = append(entities, models.ConflictEntity{
			ID:           ev.EventID,
			Lat:          lat,
			Lng:          lng,
			EventDate:    ev.EventDate,
			EventType:    ev.EventType,
			SubEventType: ev.SubEventType,
			Actor1:       ev.Actor1,
			Actor2:       ev.Actor2,
			Country:      ev.Country,
			Admin1:       ev.Admin1,
			Location:     ev.Location,
			Fatalities:   fatalities,
			Notes:        ev.Notes,
			Source:        ev.Source,
			Timestamp:    string(ev.Timestamp),
		})
	}

	return entities, nil
}

func (w *ConflictWorker) persist(ctx context.Context, entities []models.ConflictEntity) {
	if len(entities) == 0 {
		return
	}

	now := time.Now()
	const batchSize = 500
	for start := 0; start < len(entities); start += batchSize {
		end := start + batchSize
		if end > len(entities) {
			end = len(entities)
		}
		batch := entities[start:end]

		var sb strings.Builder
		sb.WriteString("INSERT INTO conflicts (acled_id, position, event_date, event_type, sub_event_type, actor1, actor2, country, admin1, location, fatalities, notes, source, acled_timestamp, recorded_at) VALUES ")

		// 15 columns, but position takes two parameters.
		const paramsPerRow = 16
		args := make([]interface{}, 0, len(batch)*paramsPerRow)
		for i, e := range batch {
			if i > 0 {
				sb.WriteString(",")
			}
			p := i * paramsPerRow
			fmt.Fprintf(&sb, "($%d,ST_SetSRID(ST_MakePoint($%d,$%d),4326)::geography,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d)",
				p+1, p+2, p+3, p+4, p+5, p+6, p+7, p+8, p+9, p+10, p+11, p+12, p+13, p+14, p+15, p+16)

			eventDate, _ := time.Parse("2006-01-02", e.EventDate)
			// ACLED timestamps are Unix seconds.
			acledTimestamp := eventDate
			if seconds, err := strconv.ParseInt(e.Timestamp, 10, 64); err == nil {
				acledTimestamp = time.Unix(seconds, 0)
			}

			args = append(args, e.ID, e.Lng, e.Lat, eventDate, e.EventType, e.SubEventType, e.Actor1, e.Actor2, e.Country, e.Admin1, e.Location, e.Fatalities, e.Notes, e.Source, acledTimestamp, now)
		}

		_, err := w.pool.Exec(ctx, sb.String(), args...)
		if err != nil {
			slog.Error("conflict persist error", "error", err)
		}
	}
}
