package config

import (
	"os"
	"strings"
)

// Config holds all configuration values loaded from environment variables.
type Config struct {
	DatabaseURL string
	RedisURL    string
	ServerAddr  string

	OpenSkyClientID     string
	OpenSkyClientSecret string

	AISHubUsername    string
	AISStreamAPIKey   string

	ACLEDUsername       string
	ACLEDPassword       string
	TicketmasterAPIKey  string
	PredictHQAPIKey     string
	OpenWeatherAPIKey   string

	JWTSecret      string
	AllowedOrigins []string

	MemgraphBoltURL  string
	MemgraphUser     string
	MemgraphPassword string
}

// Load reads configuration from environment variables, applying defaults where appropriate.
func Load() *Config {
	return &Config{
		DatabaseURL: getEnv("DATABASE_URL", "postgres://godseye:godseye@localhost:5432/globaltracker?sslmode=disable"),
		RedisURL:    getEnv("REDIS_URL", "redis://localhost:6379"),
		ServerAddr:  getEnv("SERVER_ADDR", ":8080"),

		OpenSkyClientID:     os.Getenv("OPENSKY_CLIENT_ID"),
		OpenSkyClientSecret: os.Getenv("OPENSKY_CLIENT_SECRET"),

		AISHubUsername:    os.Getenv("AISHUB_USERNAME"),
		AISStreamAPIKey:   os.Getenv("AISSTREAM_API_KEY"),

		ACLEDUsername:       os.Getenv("ACLED_USERNAME"),
		ACLEDPassword:       os.Getenv("ACLED_PASSWORD"),
		TicketmasterAPIKey:  os.Getenv("TICKETMASTER_API_KEY"),
		PredictHQAPIKey:     os.Getenv("PREDICTHQ_API_KEY"),
		OpenWeatherAPIKey:   os.Getenv("OPENWEATHER_API_KEY"),

		JWTSecret:      os.Getenv("JWT_SECRET"),
		AllowedOrigins: parseOrigins(getEnv("ALLOWED_ORIGINS", "http://localhost:5173,http://localhost:3000")),

		MemgraphBoltURL:  getEnv("MEMGRAPH_BOLT_URL", "bolt://localhost:7687"),
		MemgraphUser:     getEnv("MEMGRAPH_USER", "memgraph"),
		MemgraphPassword: os.Getenv("MEMGRAPH_PASSWORD"),
	}
}

func parseOrigins(raw string) []string {
	parts := strings.Split(raw, ",")
	origins := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			origins = append(origins, p)
		}
	}
	return origins
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
