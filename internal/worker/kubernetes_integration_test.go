package worker

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bjo4/multiplayer-agents/internal/domain"
	"github.com/google/uuid"
)

// These exercise a real API server. They are skipped unless KUBERNETES_API_URL
// points at one, so the default `go test ./...` stays hermetic.
//
//	KUBERNETES_API_URL=https://127.0.0.1:6443 \
//	KUBERNETES_TOKEN=... KUBERNETES_CA_CERT="$(cat ca.pem)" \
//	go test ./internal/worker -run Integration
func integrationRuntime(t *testing.T) *Kubernetes {
	t.Helper()
	apiURL := os.Getenv("KUBERNETES_API_URL")
	if apiURL == "" {
		t.Skip("set KUBERNETES_API_URL to run the Kubernetes integration tests")
	}
	runtime, err := NewKubernetes(KubernetesConfig{
		APIURL:             apiURL,
		Token:              os.Getenv("KUBERNETES_TOKEN"),
		CACert:             []byte(os.Getenv("KUBERNETES_CA_CERT")),
		Namespace:          envOr("RUNTIME_NAMESPACE", "agent-platform-runtime"),
		InsecureSkipVerify: os.Getenv("KUBERNETES_INSECURE_SKIP_VERIFY") == "true",
	}, "ws://control-plane:8080")
	if err != nil {
		t.Fatalf("NewKubernetes: %v", err)
	}
	return runtime
}

func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

// integrationJob runs busybox rather than a real Agent image: this is testing
// the runtime provider's lifecycle, not the Agent Protocol.
func integrationJob(t *testing.T, command []string, exitAfter time.Duration) domain.RuntimeJob {
	t.Helper()
	job := domain.RuntimeJob{
		Session:    domain.Session{ID: uuid.NewString(), Input: json.RawMessage(`{}`)},
		AgentToken: "integration-token",
	}
	job.Agent.Name = "integration"
	job.Agent.Manifest.Runtime.RuntimeSpec = domain.RuntimeSpec{
		Image: "busybox:1.37", Command: command, User: "10001:10001",
		TimeoutSecs: int64(exitAfter.Seconds()) + 120,
		Resources:   domain.RuntimeResources{CPUs: 0.2, MemoryMB: 64, PIDsLimit: 32},
	}
	return job
}

func waitForState(t *testing.T, runtime *Kubernetes, sessionID, want string, timeout time.Duration) ContainerState {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last ContainerState
	for time.Now().Before(deadline) {
		state, err := runtime.Inspect(context.Background(), sessionID)
		if err != nil {
			t.Fatalf("Inspect: %v", err)
		}
		last = state
		if state.Status == want {
			return state
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("pod never reached %q; last state was %+v", want, last)
	return last
}

func TestIntegrationKubernetesRunsAndReapsASession(t *testing.T) {
	runtime := integrationRuntime(t)
	job := integrationJob(t, []string{"sh", "-c", "echo working; sleep 2"}, 2*time.Second)
	sessionID := job.Session.ID
	t.Cleanup(func() { runtime.Cleanup(context.Background(), sessionID) })

	name, err := runtime.Start(context.Background(), job)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if name != podName(sessionID) {
		t.Fatalf("Start returned %q", name)
	}
	if err := runtime.Launch(context.Background(), sessionID); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	waitForState(t, runtime, sessionID, "running", 90*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	code, err := runtime.Wait(ctx, sessionID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}

	runtime.Cleanup(context.Background(), sessionID)
	// Cleanup must leave nothing behind for recovery to trip over.
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := runtime.Inspect(context.Background(), sessionID); err == ErrContainerNotFound {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatal("the pod survived Cleanup")
}

func TestIntegrationKubernetesReportsAFailedAgent(t *testing.T) {
	runtime := integrationRuntime(t)
	job := integrationJob(t, []string{"sh", "-c", "exit 7"}, time.Second)
	sessionID := job.Session.ID
	t.Cleanup(func() { runtime.Cleanup(context.Background(), sessionID) })

	if _, err := runtime.Start(context.Background(), job); err != nil {
		t.Fatalf("Start: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	code, err := runtime.Wait(ctx, sessionID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	// A non-zero exit is what makes the worker fail the Session rather than
	// report success.
	if code != 7 {
		t.Fatalf("exit code = %d, want 7", code)
	}
	state, err := runtime.Inspect(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if state.Status != "exited" || state.Running || state.ExitCode != 7 {
		t.Fatalf("unexpected state: %+v", state)
	}
}

// A missing workload is what tells the worker to requeue a Session instead of
// failing it, so the distinction has to survive a real API round trip.
func TestIntegrationKubernetesReportsAMissingWorkload(t *testing.T) {
	runtime := integrationRuntime(t)
	if _, err := runtime.Inspect(context.Background(), uuid.NewString()); err != ErrContainerNotFound {
		t.Fatalf("Inspect on a missing pod = %v, want ErrContainerNotFound", err)
	}
}

func TestIntegrationKubernetesMountsSessionSecrets(t *testing.T) {
	runtime := integrationRuntime(t)
	job := integrationJob(t, []string{"sh", "-c",
		"test -r " + secretMountPath + "/service-token && " +
			"grep -q integration-secret-value " + secretMountPath + "/service-token"}, time.Second)
	job.Secrets = []domain.RuntimeSecret{{
		MountPath: secretMountPath + "/service-token",
		Value:     []byte("integration-secret-value"),
	}}
	sessionID := job.Session.ID
	t.Cleanup(func() { runtime.Cleanup(context.Background(), sessionID) })

	if _, err := runtime.Start(context.Background(), job); err != nil {
		t.Fatalf("Start: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	code, err := runtime.Wait(ctx, sessionID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	// The container asserts the secret is present and readable; a non-zero exit
	// means the mount did not arrive.
	if code != 0 {
		t.Fatalf("the session secret was not mounted readable; exit code %d", code)
	}
}

func TestIntegrationKubernetesRestoresACheckpoint(t *testing.T) {
	runtime := integrationRuntime(t)
	job := integrationJob(t, []string{"sh", "-c",
		"grep -q restored-state /workspace/.agent-platform/checkpoint"}, time.Second)
	job.Checkpoint = &domain.RuntimeCheckpoint{
		ID: uuid.NewString(), Format: "text/plain", SHA256: "unused",
		Value: []byte("restored-state"),
	}
	sessionID := job.Session.ID
	t.Cleanup(func() { runtime.Cleanup(context.Background(), sessionID) })

	if _, err := runtime.Start(context.Background(), job); err != nil {
		t.Fatalf("Start: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	code, err := runtime.Wait(ctx, sessionID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if code != 0 {
		t.Fatalf("the checkpoint did not reach the workspace; exit code %d", code)
	}
}

func TestIntegrationKubernetesRefusesAnOversizedCheckpoint(t *testing.T) {
	runtime := integrationRuntime(t)
	job := integrationJob(t, []string{"true"}, time.Second)
	job.Checkpoint = &domain.RuntimeCheckpoint{
		ID: uuid.NewString(), Format: "application/octet-stream",
		Value: make([]byte, checkpointLimit+1),
	}
	t.Cleanup(func() { runtime.Cleanup(context.Background(), job.Session.ID) })

	// Better a clear refusal than a Secret the API server rejects with its own
	// size error halfway through Start.
	if _, err := runtime.Start(context.Background(), job); err == nil {
		t.Fatal("an oversized checkpoint was accepted")
	}
}

func TestIntegrationKubernetesStopsARunningSession(t *testing.T) {
	runtime := integrationRuntime(t)
	job := integrationJob(t, []string{"sleep", "600"}, 600*time.Second)
	sessionID := job.Session.ID
	t.Cleanup(func() { runtime.Cleanup(context.Background(), sessionID) })

	if _, err := runtime.Start(context.Background(), job); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitForState(t, runtime, sessionID, "running", 90*time.Second)

	if err := runtime.Stop(context.Background(), sessionID, 5); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := runtime.Inspect(context.Background(), sessionID); err == ErrContainerNotFound {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatal("the pod was still present after Stop")
}

func TestIntegrationKubernetesWritesTheEgressNetworkPolicy(t *testing.T) {
	runtime := integrationRuntime(t)
	// Applying twice must be safe; the worker does it on every start-up.
	for range 2 {
		if err := runtime.EnsureNetworkPolicy(context.Background()); err != nil {
			t.Fatalf("EnsureNetworkPolicy: %v", err)
		}
	}
}

func stdioToolCall(t *testing.T, arguments string) StdioToolCall {
	t.Helper()
	return StdioToolCall{
		ID:         uuid.NewString(),
		SessionID:  uuid.NewString(),
		ServerID:   uuid.NewString(),
		Image:      envOr("STDIO_MCP_IMAGE", "multiplayer-agent-platform/stdio-mcp-server:local"),
		Command:    []string{"python", "-u", "/srv/server.py"},
		Env:        map[string]string{"MCP_CREDENTIAL": "integration-credential", "E2E_DECLARED": "declared-value"},
		ProxyToken: "integration-token",
		RequestID:  "req-" + uuid.NewString(),
		Params:     json.RawMessage(`{"name":"echo","arguments":` + arguments + `}`),
		TimeoutSec: 120,
	}
}

// The fixture server refuses tools/call before initialize, so a result proves
// the worker performed the MCP handshake over the attach stream.
func TestIntegrationKubernetesRunsAStdioMCPTool(t *testing.T) {
	runtime := integrationRuntime(t)
	call := stdioToolCall(t, `{"message":"attached tool call"}`)

	response, err := runtime.RunStdioTool(context.Background(), call, StdioLimits{})
	if err != nil {
		t.Fatalf("RunStdioTool: %v", err)
	}

	var envelope struct {
		ID     string `json:"id"`
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(response, &envelope); err != nil {
		t.Fatalf("decode: %v (%s)", err, response)
	}
	if envelope.ID != call.RequestID {
		t.Fatalf("answered a different request: %q", envelope.ID)
	}
	if len(envelope.Result.Content) == 0 {
		t.Fatalf("empty tool result: %s", response)
	}

	text := envelope.Result.Content[0].Text
	echoed := map[string]any{}
	if err := json.Unmarshal([]byte(strings.TrimPrefix(text, "stdio echo: ")), &echoed); err != nil {
		t.Fatalf("decode echo: %v (%s)", err, text)
	}
	if echoed["credentialPresent"] != true {
		t.Error("the bound credential did not reach the tool pod")
	}
	if echoed["declaredEnv"] != "declared-value" {
		t.Error("the registered environment was not applied")
	}
	arguments, _ := echoed["arguments"].(map[string]any)
	if arguments["message"] != "attached tool call" {
		t.Errorf("tool arguments were not forwarded: %+v", arguments)
	}
}

// Each call gets its own workload, and nothing may survive it.
func TestIntegrationKubernetesReapsTheStdioToolPod(t *testing.T) {
	runtime := integrationRuntime(t)
	call := stdioToolCall(t, `{"message":"reaped"}`)

	if _, err := runtime.RunStdioTool(context.Background(), call, StdioLimits{}); err != nil {
		t.Fatalf("RunStdioTool: %v", err)
	}
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := runtime.client.getPod(context.Background(), toolPodName(call.ID)); isNotFound(err) {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatal("the stdio tool pod survived the call")
}

func TestIntegrationKubernetesReportsAnUnstartableStdioImage(t *testing.T) {
	runtime := integrationRuntime(t)
	call := stdioToolCall(t, `{}`)
	call.Image = "example.invalid/definitely-missing:0"
	call.TimeoutSec = 20
	t.Cleanup(func() {
		_ = runtime.client.deletePod(context.Background(), toolPodName(call.ID), 0)
	})

	// A pod that never starts must fail the call rather than hang until the
	// Agent's own timeout.
	if _, err := runtime.RunStdioTool(context.Background(), call, StdioLimits{}); err == nil {
		t.Fatal("an unstartable image reported success")
	}
}

func TestIntegrationKubernetesRejectsAnIncompleteStdioRegistration(t *testing.T) {
	runtime := integrationRuntime(t)
	for _, call := range []StdioToolCall{
		{ID: uuid.NewString(), Command: []string{"server"}},
		{ID: uuid.NewString(), Image: "tool:local"},
	} {
		if _, err := runtime.RunStdioTool(context.Background(), call, StdioLimits{}); err == nil {
			t.Errorf("expected a rejection for %+v", call)
		}
	}
}
