package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Address string
	// MetricsAddress carries the Prometheus endpoint on its own listener. The
	// API address is reachable by tenants and the registry is operational
	// detail, so the two are never served together. Empty disables the endpoint.
	MetricsAddress   string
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
	OIDC             OIDC
	Tracing          Tracing
}

// Tracing configures span export. The environment variable names are the
// OpenTelemetry ones even though the implementation is not the SDK: an operator
// configuring a collector should not have to learn a second vocabulary.
type Tracing struct {
	// Endpoint is the OTLP/HTTP base, such as http://tempo:4318. Empty disables
	// tracing: no spans are started and nothing is exported.
	Endpoint    string
	ServiceName string
	SampleRatio float64
}

// OIDC is installation-level trust configuration. It decides who may
// authenticate at all, so it comes from the environment rather than the API.
type OIDC struct {
	Issuer         string
	ClientID       string
	ClientSecret   string
	Scopes         []string
	AllowedDomains []string
	Label          string
	// AllowInsecure permits a plaintext issuer outside loopback. Development
	// and the end-to-end suite only.
	AllowInsecure bool
}

func Load() (Config, error) {
	cfg := Config{
		Address:          env("ADDRESS", ":8080"),
		MetricsAddress:   envOptional("METRICS_ADDRESS", ":9090"),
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
		Tracing: Tracing{
			Endpoint:    strings.TrimRight(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"), "/"),
			ServiceName: env("OTEL_SERVICE_NAME", "agent-platform-control-plane"),
			SampleRatio: envFloat("OTEL_TRACES_SAMPLER_ARG", 1),
		},
		OIDC: OIDC{
			Issuer:         strings.TrimRight(os.Getenv("OIDC_ISSUER"), "/"),
			ClientID:       os.Getenv("OIDC_CLIENT_ID"),
			ClientSecret:   os.Getenv("OIDC_CLIENT_SECRET"),
			Scopes:         splitList(env("OIDC_SCOPES", "openid email profile")),
			AllowedDomains: splitList(os.Getenv("OIDC_ALLOWED_DOMAINS")),
			Label:          env("OIDC_LABEL", "single sign-on"),
			AllowInsecure:  envBool("OIDC_ALLOW_INSECURE_ISSUER", false),
		},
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

// splitList accepts both comma and space separated values so OIDC_SCOPES can be
// written the way the provider documents it.
func splitList(value string) []string {
	fields := strings.FieldsFunc(value, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n'
	})
	var result []string
	for _, field := range fields {
		if trimmed := strings.TrimSpace(field); trimmed != "" {
			result = append(result, trimmed)
		}
	}
	return result
}

func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

// envOptional tells an unset variable apart from one deliberately set empty,
// which is how an endpoint is turned off. env cannot: it reads both as absent
// and hands back the fallback, so METRICS_ADDRESS="" would still open a port.
func envOptional(key, fallback string) string {
	if value, ok := os.LookupEnv(key); ok {
		return value
	}
	return fallback
}

// envFloat is used for the sampling ratio, where an unparseable value must not
// silently become "sample nothing".
func envFloat(key string, fallback float64) float64 {
	value := os.Getenv(key)
	if value == "" {
		return fallback
	}
	parsed, err := strconv.ParseFloat(value, 64)
	if err != nil || parsed < 0 || parsed > 1 {
		return fallback
	}
	return parsed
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
