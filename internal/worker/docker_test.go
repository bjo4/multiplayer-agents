package worker

import "testing"

func TestModelControlURL(t *testing.T) {
	tests := map[string]string{
		"ws://control-plane:8080":    "http://control-plane:8080",
		"wss://agents.example.test":  "https://agents.example.test",
		"http://control-plane:8080/": "http://control-plane:8080",
	}
	for input, expected := range tests {
		if actual := modelControlURL(input); actual != expected {
			t.Errorf("modelControlURL(%q) = %q; want %q", input, actual, expected)
		}
	}
}

func TestEgressProxyURLContainsSessionCredentials(t *testing.T) {
	actual := egressProxyURL("ws://control-plane:8080", "session", "token/value")
	expected := "http://session:token%2Fvalue@control-plane:8080"
	if actual != expected {
		t.Fatalf("egressProxyURL() = %q; want %q", actual, expected)
	}
}
