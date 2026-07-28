package httpapi

import (
	"encoding/base64"
	"testing"
)

func TestProxyCredentials(t *testing.T) {
	value := base64.StdEncoding.EncodeToString([]byte("session:token"))
	sessionID, token, ok := proxyCredentials("Basic " + value)
	if !ok || sessionID != "session" || token != "token" {
		t.Fatalf("unexpected credentials: %q %q %v", sessionID, token, ok)
	}
}

func TestEgressAllowed(t *testing.T) {
	allow := []string{"api.example.com", "*.docs.example.com:443", "https://models.example.net"}
	tests := []struct {
		target string
		want   bool
	}{
		{"api.example.com:443", true},
		{"v1.docs.example.com:443", true},
		{"docs.example.com:443", false},
		{"v1.docs.example.com:80", false},
		{"models.example.net:443", true},
		{"example.com:443", false},
	}
	for _, test := range tests {
		if got := egressAllowed(allow, test.target); got != test.want {
			t.Errorf("egressAllowed(%q) = %v, want %v", test.target, got, test.want)
		}
	}
}
