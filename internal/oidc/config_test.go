package oidc

import "testing"

func enabled() Config {
	return Config{
		Issuer:       "https://idp.example.test",
		ClientID:     "client-1",
		ClientSecret: "secret",
		RedirectURL:  "https://console.example.test/api/v1/auth/oidc/callback",
	}
}

func TestConfigIsDisabledUntilFullySpecified(t *testing.T) {
	if (Config{}).Enabled() {
		t.Error("an empty config reported itself enabled")
	}
	for _, mutate := range []func(*Config){
		func(c *Config) { c.Issuer = "" },
		func(c *Config) { c.ClientID = "" },
		func(c *Config) { c.RedirectURL = "" },
	} {
		config := enabled()
		mutate(&config)
		if config.Enabled() {
			t.Errorf("a partial config reported itself enabled: %+v", config)
		}
	}
}

func TestConfigValidateRejectsUnusableSettings(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Config)
	}{
		{"plaintext issuer", func(c *Config) { c.Issuer = "http://idp.example.test" }},
		{"relative issuer", func(c *Config) { c.Issuer = "idp.example.test" }},
		{"missing client secret", func(c *Config) { c.ClientSecret = "" }},
	}
	for _, test := range tests {
		config := enabled()
		test.mutate(&config)
		if err := config.Validate(); err == nil {
			t.Errorf("%s was accepted", test.name)
		}
	}
}

// Plain HTTP is allowed on loopback so a local IdP can be used in development.
func TestConfigValidateAllowsLoopbackHTTP(t *testing.T) {
	config := enabled()
	config.Issuer = "http://localhost:9000"
	if err := config.Validate(); err != nil {
		t.Fatalf("loopback issuer was rejected: %v", err)
	}
}

func TestConfigValidateIgnoresDisabledConfig(t *testing.T) {
	if err := (Config{}).Validate(); err != nil {
		t.Fatalf("a disabled config must not fail startup: %v", err)
	}
}

func TestAllowsEmailWithoutAnAllowlist(t *testing.T) {
	config := enabled()
	if !config.AllowsEmail("anyone@anywhere.test") {
		t.Fatal("an empty allowlist must allow every authenticated account")
	}
}

func TestAllowsEmailAppliesTheDomainAllowlist(t *testing.T) {
	config := enabled()
	config.AllowedDomains = []string{"example.test", "@partner.test"}

	for _, email := range []string{"a@example.test", "b@EXAMPLE.test", "c@partner.test"} {
		if !config.AllowsEmail(email) {
			t.Errorf("%q should be allowed", email)
		}
	}
	for _, email := range []string{
		"d@evil.test",
		"e@notexample.test",
		// A domain in the local part must not satisfy the check.
		"example.test@evil.test",
		"no-at-sign",
		"",
	} {
		if config.AllowsEmail(email) {
			t.Errorf("%q should be refused", email)
		}
	}
}

func TestCodeChallengeIsTheS256OfTheVerifier(t *testing.T) {
	// RFC 7636 appendix B.
	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	if got := CodeChallenge(verifier); got != "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM" {
		t.Fatalf("CodeChallenge = %q", got)
	}
}

func TestRandomValueIsUnguessableAndDistinct(t *testing.T) {
	first, err := RandomValue()
	if err != nil {
		t.Fatal(err)
	}
	second, err := RandomValue()
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("RandomValue repeated itself")
	}
	if len(first) < 40 {
		t.Fatalf("RandomValue is too short to be a state or nonce: %q", first)
	}
}
