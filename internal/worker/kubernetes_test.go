package worker

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bjo4/multiplayer-agents/internal/domain"
)

func testKubernetes(t *testing.T) *Kubernetes {
	t.Helper()
	runtime, err := NewKubernetes(KubernetesConfig{
		APIURL: "https://kubernetes.example.test", Token: "token", Namespace: "agents",
	}, "ws://control-plane:8080")
	if err != nil {
		t.Fatalf("NewKubernetes: %v", err)
	}
	return runtime
}

func testJob() domain.RuntimeJob {
	job := domain.RuntimeJob{
		Session:    domain.Session{ID: "s-1", Input: json.RawMessage(`{"topic":"x"}`)},
		AgentToken: "agent-token",
	}
	job.Agent.Name = "research"
	job.Agent.Manifest.Runtime.RuntimeSpec = domain.RuntimeSpec{
		Image: "example/agent:1.0", User: "10001:10002", TimeoutSecs: 900,
		Resources: domain.RuntimeResources{CPUs: 0.5, MemoryMB: 256, PIDsLimit: 64},
	}
	return job
}

// spec walks the pod document by path so assertions read like the YAML would.
func spec(t *testing.T, pod map[string]any, path ...string) any {
	t.Helper()
	var current any = pod
	for _, key := range path {
		object, ok := current.(map[string]any)
		if !ok {
			t.Fatalf("path %v: %q is not an object", path, key)
		}
		current, ok = object[key]
		if !ok {
			t.Fatalf("path %v: %q is missing", path, key)
		}
	}
	return current
}

func agentContainer(t *testing.T, pod map[string]any) map[string]any {
	t.Helper()
	containers, ok := spec(t, pod, "spec", "containers").([]any)
	if !ok || len(containers) != 1 {
		t.Fatalf("expected exactly one container, got %v", containers)
	}
	return containers[0].(map[string]any)
}

// An Agent is untrusted. A projected service account token would hand it a
// credential for the cluster API, which is strictly worse than anything the
// Docker runtime exposes.
func TestPodRefusesItsServiceAccountToken(t *testing.T) {
	pod := testKubernetes(t).podSpec(testJob(), false)
	if spec(t, pod, "spec", "automountServiceAccountToken") != false {
		t.Fatal("the Agent pod would receive a cluster API token")
	}
	if spec(t, pod, "spec", "enableServiceLinks") != false {
		t.Error("service link environment variables leak cluster topology")
	}
}

func TestPodReproducesTheDockerIsolation(t *testing.T) {
	pod := testKubernetes(t).podSpec(testJob(), false)
	container := agentContainer(t, pod)
	security := container["securityContext"].(map[string]any)

	if security["readOnlyRootFilesystem"] != true {
		t.Error("the root filesystem is writable")
	}
	if security["allowPrivilegeEscalation"] != false {
		t.Error("privilege escalation is allowed")
	}
	if security["privileged"] != true && security["privileged"] != false {
		t.Error("privileged is unset")
	} else if security["privileged"] != false {
		t.Error("the container is privileged")
	}
	dropped := security["capabilities"].(map[string]any)["drop"].([]string)
	if len(dropped) != 1 || dropped[0] != "ALL" {
		t.Errorf("capabilities were not dropped: %v", dropped)
	}

	podSecurity := spec(t, pod, "spec", "securityContext").(map[string]any)
	if podSecurity["runAsNonRoot"] != true {
		t.Error("the pod may run as root")
	}
	if podSecurity["runAsUser"] != int64(10001) || podSecurity["runAsGroup"] != int64(10002) {
		t.Errorf("the Manifest runtime user was not applied: %+v", podSecurity)
	}
	if podSecurity["seccompProfile"].(map[string]any)["type"] != "RuntimeDefault" {
		t.Error("the default seccomp profile is not applied")
	}
}

func TestPodAppliesManifestResourceLimits(t *testing.T) {
	pod := testKubernetes(t).podSpec(testJob(), false)
	limits := agentContainer(t, pod)["resources"].(map[string]any)["limits"].(map[string]any)

	if limits["cpu"] != "0.5" || limits["memory"] != "256Mi" {
		t.Fatalf("unexpected limits: %+v", limits)
	}
	// The Manifest timeout has to bound the workload even if the worker stops
	// watching it.
	if spec(t, pod, "spec", "activeDeadlineSeconds") != int64(900) {
		t.Errorf("activeDeadlineSeconds = %v", spec(t, pod, "spec", "activeDeadlineSeconds"))
	}
	if spec(t, pod, "spec", "restartPolicy") != "Never" {
		t.Error("a failed Agent would be restarted")
	}
}

func TestPodRoutesEgressThroughTheSessionProxy(t *testing.T) {
	pod := testKubernetes(t).podSpec(testJob(), false)
	env := map[string]string{}
	for _, entry := range agentContainer(t, pod)["env"].([]any) {
		item := entry.(map[string]any)
		env[item["name"].(string)] = item["value"].(string)
	}

	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		if !strings.Contains(env[key], "s-1:agent-token@") {
			t.Errorf("%s does not carry the Session proxy credentials: %q", key, env[key])
		}
	}
	if env["AGENT_PLATFORM_SESSION_ID"] != "s-1" {
		t.Errorf("session id = %q", env["AGENT_PLATFORM_SESSION_ID"])
	}
	if !strings.HasSuffix(env["AGENT_PLATFORM_AGENT_URL"], "/agent/v1/sessions/s-1/connect") {
		t.Errorf("agent url = %q", env["AGENT_PLATFORM_AGENT_URL"])
	}
	// The control plane must not be proxied through itself.
	if !strings.Contains(env["NO_PROXY"], "control-plane") {
		t.Errorf("NO_PROXY = %q", env["NO_PROXY"])
	}
}

func TestPodMountsSessionSecretsReadOnly(t *testing.T) {
	pod := testKubernetes(t).podSpec(testJob(), true)

	var mount map[string]any
	for _, entry := range agentContainer(t, pod)["volumeMounts"].([]any) {
		item := entry.(map[string]any)
		if item["mountPath"] == secretMountPath {
			mount = item
		}
	}
	if mount == nil {
		t.Fatal("the secret volume was not mounted")
	}
	if mount["readOnly"] != true {
		t.Error("the secret mount is writable")
	}

	var volume map[string]any
	for _, entry := range spec(t, pod, "spec", "volumes").([]any) {
		item := entry.(map[string]any)
		if item["name"] == "session-secrets" {
			volume = item
		}
	}
	if volume == nil {
		t.Fatal("the secret volume was not declared")
	}
	if volume["secret"].(map[string]any)["defaultMode"] != 0o400 {
		t.Error("secret files are not owner-read-only")
	}
}

func TestPodOmitsTheSecretVolumeWhenThereAreNoSecrets(t *testing.T) {
	pod := testKubernetes(t).podSpec(testJob(), false)
	for _, entry := range spec(t, pod, "spec", "volumes").([]any) {
		if entry.(map[string]any)["name"] == "session-secrets" {
			t.Fatal("a secret volume was declared without any secrets")
		}
	}
	if _, hasInit := spec(t, pod, "spec").(map[string]any)["initContainers"]; hasInit {
		t.Fatal("an init container was added without a checkpoint")
	}
}

func TestPodRestoresACheckpointThroughAnInitContainer(t *testing.T) {
	job := testJob()
	job.Checkpoint = &domain.RuntimeCheckpoint{
		ID: "cp-1", Format: "text/plain", SHA256: "abc", Value: []byte("state"),
	}
	pod := testKubernetes(t).podSpec(job, true)

	initContainers, ok := spec(t, pod, "spec", "initContainers").([]any)
	if !ok || len(initContainers) != 1 {
		t.Fatalf("expected one init container, got %v", initContainers)
	}
	env := map[string]string{}
	for _, entry := range agentContainer(t, pod)["env"].([]any) {
		item := entry.(map[string]any)
		env[item["name"].(string)] = item["value"].(string)
	}
	if env["AGENT_PLATFORM_CHECKPOINT_ID"] != "cp-1" {
		t.Errorf("checkpoint id = %q", env["AGENT_PLATFORM_CHECKPOINT_ID"])
	}
	if env["AGENT_PLATFORM_CHECKPOINT_PATH"] != "/workspace/.agent-platform/checkpoint" {
		t.Errorf("checkpoint path = %q", env["AGENT_PLATFORM_CHECKPOINT_PATH"])
	}
}

func TestPodSpecSerializesToJSON(t *testing.T) {
	// The spec is handed to the API server as JSON, so an unserializable value
	// would only surface at runtime.
	if _, err := json.Marshal(testKubernetes(t).podSpec(testJob(), true)); err != nil {
		t.Fatalf("pod spec is not serializable: %v", err)
	}
}

// Pause is signalled rather than frozen, and a failure to signal has to surface
// so the Session does not sit in `pausing` waiting for a state it never reaches.
func TestKubernetesReportsAFailedPause(t *testing.T) {
	runtime := testKubernetes(t)
	if !runtime.Capabilities().Pause {
		t.Fatal("pause is reported as unsupported")
	}
	// The API server address does not resolve, so signalling cannot succeed.
	if err := runtime.Pause(t.Context(), "s-1"); err == nil {
		t.Error("Pause reported success without reaching the container")
	}
	if err := runtime.Resume(t.Context(), "s-1"); err == nil {
		t.Error("Resume reported success without reaching the container")
	}
}

func TestSplitRuntimeUser(t *testing.T) {
	tests := []struct {
		value     string
		uid, gid  int64
		supported bool
	}{
		{"10001:10002", 10001, 10002, true},
		{"10001", 10001, 10001, true},
		{"", 0, 0, false},
		{"agent", 0, 0, false},
	}
	for _, test := range tests {
		uid, gid, ok := splitRuntimeUser(test.value)
		if ok != test.supported || uid != test.uid || gid != test.gid {
			t.Errorf("splitRuntimeUser(%q) = %d,%d,%v", test.value, uid, gid, ok)
		}
	}
}

func TestSecretKeyFlattensNestedMountPaths(t *testing.T) {
	// Kubernetes Secret keys cannot contain slashes.
	if got := secretKey("nested/service-token"); got != "nested_service-token" {
		t.Fatalf("secretKey = %q", got)
	}
}

func TestPodStatusExitCode(t *testing.T) {
	running := podStatus{Phase: "Running", ContainerStatuses: []containerStatus{{Name: agentContainerName}}}
	running.ContainerStatuses[0].State.Running = &struct {
		StartedAt string `json:"startedAt"`
	}{StartedAt: "now"}
	if _, done := running.exitCode(); done {
		t.Error("a running pod reported an exit code")
	}

	finished := podStatus{Phase: "Failed", ContainerStatuses: []containerStatus{{Name: agentContainerName}}}
	finished.ContainerStatuses[0].State.Terminated = &struct {
		ExitCode int    `json:"exitCode"`
		Reason   string `json:"reason"`
	}{ExitCode: 3, Reason: "Error"}
	if code, done := finished.exitCode(); !done || code != 3 {
		t.Errorf("exitCode = %d, %v", code, done)
	}

	// Without container status yet, the phase is the only signal.
	if code, done := (podStatus{Phase: "Succeeded"}).exitCode(); !done || code != 0 {
		t.Errorf("succeeded phase = %d, %v", code, done)
	}
	if _, done := (podStatus{Phase: "Pending"}).exitCode(); done {
		t.Error("a pending pod reported an exit code")
	}
}

func testToolCall() StdioToolCall {
	return StdioToolCall{
		ID: "exec-1", SessionID: "s-1", ServerID: "srv-1",
		Image: "example/mcp:1.0", Command: []string{"mcp-docs", "--stdio"},
		Env:        map[string]string{"MCP_CREDENTIAL": "tool-secret", "DOCS_ROOT": "/srv"},
		ProxyToken: "agent-token", RequestID: "req-1", TimeoutSec: 60,
		Params: json.RawMessage(`{"name":"echo","arguments":{}}`),
	}
}

func toolContainer(t *testing.T, pod map[string]any) map[string]any {
	t.Helper()
	containers := spec(t, pod, "spec", "containers").([]any)
	if len(containers) != 1 {
		t.Fatalf("expected one container, got %d", len(containers))
	}
	return containers[0].(map[string]any)
}

// Attaching needs an open stdin, and stdinOnce would close it the moment the
// first attach detaches, which would break a retried call.
func TestToolPodKeepsStdinOpenForAttach(t *testing.T) {
	pod := testKubernetes(t).toolPodSpec(testToolCall(), StdioLimits{})
	container := toolContainer(t, pod)

	if container["stdin"] != true {
		t.Error("stdin is closed, so attach cannot write the handshake")
	}
	if container["stdinOnce"] != false {
		t.Error("stdinOnce would close stdin after the first detach")
	}
	if container["tty"] != false {
		t.Error("a tty would merge stdout and stderr into one stream")
	}
	if container["name"] != toolContainerName {
		t.Errorf("container name = %v; attach targets it by name", container["name"])
	}
}

func TestToolPodIsIsolatedAndDisposable(t *testing.T) {
	pod := testKubernetes(t).toolPodSpec(testToolCall(), StdioLimits{})
	container := toolContainer(t, pod)
	security := container["securityContext"].(map[string]any)

	if spec(t, pod, "spec", "automountServiceAccountToken") != false {
		t.Error("the tool pod would receive a cluster API token")
	}
	if security["readOnlyRootFilesystem"] != true || security["allowPrivilegeEscalation"] != false {
		t.Errorf("weak security context: %+v", security)
	}
	if dropped := security["capabilities"].(map[string]any)["drop"].([]string); dropped[0] != "ALL" {
		t.Errorf("capabilities were not dropped: %v", dropped)
	}
	if spec(t, pod, "spec", "restartPolicy") != "Never" {
		t.Error("a failed tool call would be retried by the cluster")
	}
}

func TestToolPodAppliesRunnerLimits(t *testing.T) {
	pod := testKubernetes(t).toolPodSpec(testToolCall(), StdioLimits{MemoryMB: 512, CPUs: 1, PIDsLimit: 64})
	limits := toolContainer(t, pod)["resources"].(map[string]any)["limits"].(map[string]any)

	if limits["cpu"] != "1" || limits["memory"] != "512Mi" {
		t.Fatalf("unexpected limits: %+v", limits)
	}
}

// The credential travels in the environment, never the command line, so it
// stays out of anything that lists process arguments.
func TestToolPodCarriesCredentialsInTheEnvironment(t *testing.T) {
	call := testToolCall()
	pod := testKubernetes(t).toolPodSpec(call, StdioLimits{})
	container := toolContainer(t, pod)

	env := map[string]string{}
	for _, entry := range container["env"].([]any) {
		item := entry.(map[string]any)
		env[item["name"].(string)] = item["value"].(string)
	}
	if env["MCP_CREDENTIAL"] != "tool-secret" || env["DOCS_ROOT"] != "/srv" {
		t.Errorf("declared environment was not applied: %+v", env)
	}
	for _, argument := range container["command"].([]string) {
		if strings.Contains(argument, "tool-secret") {
			t.Fatal("the credential leaked onto the command line")
		}
	}
	// The tool server's egress is governed by the calling Session's proxy.
	if !strings.Contains(env["HTTP_PROXY"], "s-1:agent-token@") {
		t.Errorf("HTTP_PROXY = %q", env["HTTP_PROXY"])
	}
}

// The egress NetworkPolicy selects session pods by label, so a tool pod has to
// carry it or it would be unrestricted.
func TestToolPodIsCoveredByTheEgressPolicy(t *testing.T) {
	pod := testKubernetes(t).toolPodSpec(testToolCall(), StdioLimits{})
	labels := spec(t, pod, "metadata", "labels").(map[string]string)

	if labels["app.kubernetes.io/part-of"] != "agent-platform-session" {
		t.Fatalf("the tool pod is outside the egress policy selector: %+v", labels)
	}
	if labels["agent-platform/session-id"] != "s-1" {
		t.Errorf("session label = %q", labels["agent-platform/session-id"])
	}
}

func TestToolPodSpecSerializesToJSON(t *testing.T) {
	if _, err := json.Marshal(testKubernetes(t).toolPodSpec(testToolCall(), StdioLimits{})); err != nil {
		t.Fatalf("tool pod spec is not serializable: %v", err)
	}
}

func TestKubernetesNowRunsStdioTools(t *testing.T) {
	if !testKubernetes(t).Capabilities().StdioTools {
		t.Fatal("stdio tools are still reported as unsupported")
	}
}
