package worker

import (
	"encoding/json"
	"testing"
)

func TestMCPHandshakeInitializesBeforeCalling(t *testing.T) {
	messages := mcpHandshake(StdioToolCall{
		RequestID: "req-1",
		Params:    json.RawMessage(`{"name":"echo","arguments":{"message":"hi"}}`),
	})
	if len(messages) != 3 {
		t.Fatalf("expected initialize, initialized, tools/call; got %d messages", len(messages))
	}

	var initialize, initialized, call map[string]any
	if err := json.Unmarshal(messages[0], &initialize); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	if err := json.Unmarshal(messages[1], &initialized); err != nil {
		t.Fatalf("initialized: %v", err)
	}
	if err := json.Unmarshal(messages[2], &call); err != nil {
		t.Fatalf("tools/call: %v", err)
	}

	if initialize["method"] != "initialize" {
		t.Errorf("first message = %v", initialize["method"])
	}
	// A notification carries no id; a server that sees one may reply to it.
	if initialized["method"] != "notifications/initialized" {
		t.Errorf("second message = %v", initialized["method"])
	}
	if _, hasID := initialized["id"]; hasID {
		t.Error("the initialized notification must not carry an id")
	}
	if call["method"] != "tools/call" || call["id"] != "req-1" {
		t.Errorf("third message = %+v", call)
	}
	params, _ := call["params"].(map[string]any)
	if params["name"] != "echo" {
		t.Errorf("tool params were not forwarded: %+v", params)
	}
}

func TestMatchRPCIDSelectsOnlyOurResponse(t *testing.T) {
	tests := []struct {
		name string
		line string
		want bool
	}{
		{"our response", `{"jsonrpc":"2.0","id":"req-1","result":{}}`, true},
		{"the initialize response", `{"jsonrpc":"2.0","id":"initialize","result":{}}`, false},
		{"another call", `{"jsonrpc":"2.0","id":"req-2","result":{}}`, false},
		{"a server notification", `{"jsonrpc":"2.0","method":"notifications/message"}`, false},
		{"a numeric id", `{"jsonrpc":"2.0","id":1,"result":{}}`, false},
		{"a null id", `{"jsonrpc":"2.0","id":null,"error":{}}`, false},
		{"log noise", `starting server...`, false},
	}
	for _, test := range tests {
		if _, got := matchRPCID([]byte(test.line), "req-1"); got != test.want {
			t.Errorf("%s: matchRPCID = %v, want %v", test.name, got, test.want)
		}
	}
}

func TestMatchRPCIDReturnsTheWholeEnvelope(t *testing.T) {
	line := `{"jsonrpc":"2.0","id":"req-1","result":{"content":[{"type":"text","text":"ok"}]}}`
	response, ok := matchRPCID([]byte(line), "req-1")
	if !ok {
		t.Fatal("expected a match")
	}
	if string(response) != line {
		t.Fatalf("response was rewritten: %s", response)
	}
}

func TestStdioLimitsFallBackToConservativeCeilings(t *testing.T) {
	limits := StdioLimits{}.withDefaults()
	if limits.MemoryMB != 256 || limits.CPUs != 0.5 || limits.PIDsLimit != 128 {
		t.Fatalf("unexpected defaults: %+v", limits)
	}

	custom := StdioLimits{MemoryMB: 512, CPUs: 2, PIDsLimit: 64}.withDefaults()
	if custom.MemoryMB != 512 || custom.CPUs != 2 || custom.PIDsLimit != 64 {
		t.Fatalf("explicit limits were overridden: %+v", custom)
	}
}

func TestRunStdioToolRejectsAnIncompleteRegistration(t *testing.T) {
	docker := Docker{Binary: "false"}
	for _, call := range []StdioToolCall{
		{ID: "e-1", Command: []string{"server"}},
		{ID: "e-1", Image: "tool:local"},
	} {
		if _, err := docker.RunStdioTool(t.Context(), call, StdioLimits{}); err == nil {
			t.Errorf("expected a rejection for %+v", call)
		}
	}
}

func TestStdioContainerNameIsScopedToTheCall(t *testing.T) {
	if got := stdioContainerName("abc"); got != "agent-platform-mcp-abc" {
		t.Fatalf("stdioContainerName = %q", got)
	}
}
