package config

import "testing"

func TestMetricsAddressDefaults(t *testing.T) {
	loaded, err := Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if loaded.MetricsAddress != ":9090" {
		t.Fatalf("expected the default metrics address, got %q", loaded.MetricsAddress)
	}
}

// Setting the variable to an empty string is how a deployment closes the
// endpoint — it is what the Helm chart passes for metrics.enabled=false. An
// env helper that reads unset and empty alike would open the port instead,
// which is the opposite of what was asked for.
func TestEmptyMetricsAddressDisablesTheEndpoint(t *testing.T) {
	t.Setenv("METRICS_ADDRESS", "")
	loaded, err := Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if loaded.MetricsAddress != "" {
		t.Fatalf("an empty METRICS_ADDRESS opened %q", loaded.MetricsAddress)
	}
}

func TestMetricsAddressIsOverridable(t *testing.T) {
	t.Setenv("METRICS_ADDRESS", "127.0.0.1:9111")
	loaded, err := Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if loaded.MetricsAddress != "127.0.0.1:9111" {
		t.Fatalf("metrics address = %q", loaded.MetricsAddress)
	}
}

// SESSION_TTL is the one value whose parse failure stops start-up, rather than
// silently falling back to a default no operator asked for.
func TestInvalidSessionTTLFailsToLoad(t *testing.T) {
	t.Setenv("SESSION_TTL", "not-a-duration")
	if _, err := Load(); err == nil {
		t.Fatal("an unparseable SESSION_TTL loaded successfully")
	}
}
