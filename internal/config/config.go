package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Address          string
	PublicURL        string
	DatabaseURL      string
	NATSURL          string
	WorkerToken      string
	CookieSecure     bool
	SessionTTL       time.Duration
	AllowedOrigin    string
	MaxRequestBytes  int64
	MaxArtifactBytes int64
	ObjectEndpoint   string
	ObjectAccessKey  string
	ObjectSecretKey  string
	ObjectBucket     string
	ObjectSecure     bool
	ObjectLocalDir   string
	SecretKey        string
}

func Load() (Config, error) {
	cfg := Config{
		Address:          env("ADDRESS", ":8080"),
		PublicURL:        strings.TrimRight(env("PUBLIC_URL", "http://localhost:8080"), "/"),
		DatabaseURL:      os.Getenv("DATABASE_URL"),
		NATSURL:          os.Getenv("NATS_URL"),
		WorkerToken:      os.Getenv("WORKER_TOKEN"),
		CookieSecure:     envBool("COOKIE_SECURE", false),
		SessionTTL:       24 * time.Hour,
		AllowedOrigin:    os.Getenv("ALLOWED_ORIGIN"),
		MaxRequestBytes:  1 << 20,
		MaxArtifactBytes: 100 << 20,
		ObjectEndpoint:   os.Getenv("OBJECT_STORE_ENDPOINT"),
		ObjectAccessKey:  os.Getenv("OBJECT_STORE_ACCESS_KEY"),
		ObjectSecretKey:  os.Getenv("OBJECT_STORE_SECRET_KEY"),
		ObjectBucket:     env("OBJECT_STORE_BUCKET", "agent-platform"),
		ObjectSecure:     envBool("OBJECT_STORE_SECURE", false),
		ObjectLocalDir:   env("OBJECT_STORE_LOCAL_DIR", "data/objects"),
		SecretKey:        os.Getenv("SECRET_ENCRYPTION_KEY"),
	}
	if value := os.Getenv("SESSION_TTL"); value != "" {
		duration, err := time.ParseDuration(value)
		if err != nil {
			return Config{}, fmt.Errorf("parse SESSION_TTL: %w", err)
		}
		cfg.SessionTTL = duration
	}
	if cfg.WorkerToken == "" {
		cfg.WorkerToken = "development-worker-token"
	}
	return cfg, nil
}

func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func envBool(key string, fallback bool) bool {
	value := os.Getenv(key)
	if value == "" {
		return fallback
	}
	result, err := strconv.ParseBool(value)
	if err != nil {
		return fallback
	}
	return result
}
