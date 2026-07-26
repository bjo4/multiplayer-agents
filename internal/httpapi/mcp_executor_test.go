package httpapi

import "testing"

func TestToolMatchesExactOrWildcard(t *testing.T) {
	if !toolMatches([]string{"search", "read"}, "search") {
		t.Fatal("exact tool should match")
	}
	if !toolMatches([]string{"*"}, "anything") {
		t.Fatal("wildcard should match")
	}
	if toolMatches([]string{"read"}, "write") {
		t.Fatal("unlisted tool should not match")
	}
}
