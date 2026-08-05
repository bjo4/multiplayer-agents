package worker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bjo4/multiplayer-agents/internal/domain"
)

const (
	agentContainerName = "agent"
	toolContainerName  = "mcp-server"
	secretMountPath    = "/run/secrets/agent-platform"
	checkpointPath     = "/workspace/.agent-platform/checkpoint"
)

// Kubernetes runs each Agent Session as a Pod.
//
// It reproduces the Docker runtime's isolation: non-root, read-only root
// filesystem, all capabilities dropped, no privilege escalation, resource
// limits from the Manifest, and outbound HTTP through the Session's egress
// proxy. It additionally refuses the pod its own service account token, which
// would otherwise hand an untrusted Agent a credential for the cluster API.
type Kubernetes struct {
	client     *kubeClient
	ControlURL string
	// CheckpointImage runs the init container that fetches a restored
	// checkpoint. It needs a shell, wget, and sha256sum.
	CheckpointImage string
	// PolicyEnforced records whether the cluster's CNI enforces NetworkPolicy.
	// The runtime writes the policy either way; this only affects what the
	// operator is told.
	PolicyEnforced bool
}

func NewKubernetes(config KubernetesConfig, controlURL string) (*Kubernetes, error) {
	client, err := newKubeClient(config)
	if err != nil {
		return nil, err
	}
	return &Kubernetes{
		client: client, ControlURL: controlURL,
		CheckpointImage: "busybox:1.37",
	}, nil
}

func (k *Kubernetes) Namespace() string { return k.client.namespace }

// Capabilities reports what this runtime can do.
//
// Pause is signalled rather than frozen; see Pause for what that costs.
func (k *Kubernetes) Capabilities() Capabilities {
	return Capabilities{Pause: true, StdioTools: true}
}

func podName(sessionID string) string    { return "agent-platform-session-" + sessionID }
func secretName(sessionID string) string { return "agent-platform-secrets-" + sessionID }

// EnsureNetworkPolicy denies Agent pods everything except the control plane, so
// the Manifest egress allowlist cannot be bypassed by talking straight out.
//
// This is only effective on a CNI that enforces NetworkPolicy. On one that does
// not, the object is accepted and ignored, and Agent pods have unrestricted
// egress.
func (k *Kubernetes) EnsureNetworkPolicy(ctx context.Context) error {
	policy := map[string]any{
		"apiVersion": "networking.k8s.io/v1",
		"kind":       "NetworkPolicy",
		"metadata": map[string]any{
			"name":      "agent-platform-session-egress",
			"namespace": k.client.namespace,
		},
		"spec": map[string]any{
			"podSelector": map[string]any{
				"matchLabels": map[string]string{"app.kubernetes.io/part-of": "agent-platform-session"},
			},
			"policyTypes": []string{"Egress"},
			"egress": []any{
				// DNS, without which the proxy host cannot be resolved.
				map[string]any{
					"ports": []any{
						map[string]any{"protocol": "UDP", "port": 53},
						map[string]any{"protocol": "TCP", "port": 53},
					},
				},
				// The control plane, which is the egress proxy and the Agent
				// Protocol endpoint.
				map[string]any{
					"to": []any{
						map[string]any{
							"podSelector": map[string]any{
								"matchLabels": map[string]string{
									"app.kubernetes.io/name": "agent-platform-control-plane",
								},
							},
							"namespaceSelector": map[string]any{},
						},
					},
				},
			},
		},
	}
	return k.client.applyNetworkPolicy(ctx, policy)
}

func (k *Kubernetes) Start(ctx context.Context, job domain.RuntimeJob) (string, error) {
	defer func() {
		for _, secret := range job.Secrets {
			for index := range secret.Value {
				secret.Value[index] = 0
			}
		}
		if job.Checkpoint != nil {
			for index := range job.Checkpoint.Value {
				job.Checkpoint.Value[index] = 0
			}
		}
	}()

	sessionID := job.Session.ID
	// A leftover pod from a previous attempt would make creation conflict.
	k.Cleanup(ctx, sessionID)

	data := map[string]string{}
	for _, secret := range job.Secrets {
		relative := strings.TrimPrefix(secret.MountPath, secretMountPath+"/")
		data[secretKey(relative)] = base64.StdEncoding.EncodeToString(secret.Value)
	}
	if len(data) > 0 {
		secret := map[string]any{
			"apiVersion": "v1", "kind": "Secret", "type": "Opaque",
			"metadata": map[string]any{
				"name":      secretName(sessionID),
				"namespace": k.client.namespace,
				"labels":    sessionLabels(sessionID),
			},
			"data": data,
		}
		if err := k.client.createSecret(ctx, secret); err != nil && !isAlreadyExists(err) {
			return "", fmt.Errorf("create session secret: %w", err)
		}
	}

	pod := k.podSpec(job, len(data) > 0)
	if err := k.client.createPod(ctx, pod); err != nil {
		k.Cleanup(context.WithoutCancel(ctx), sessionID)
		return "", fmt.Errorf("create agent pod: %w", err)
	}
	return podName(sessionID), nil
}

func sessionLabels(sessionID string) map[string]string {
	return map[string]string{
		"app.kubernetes.io/part-of": "agent-platform-session",
		"agent-platform/session-id": sessionID,
	}
}

// secretKey maps a Manifest mount path onto a Secret key. Kubernetes keys
// cannot contain slashes, so nested paths are flattened and restored by the
// items projection in the pod spec.
func secretKey(relative string) string {
	return strings.ReplaceAll(relative, "/", "_")
}

func (k *Kubernetes) podSpec(job domain.RuntimeJob, hasSecret bool) map[string]any {
	sessionID := job.Session.ID
	manifest := job.Agent.Manifest
	proxyURL := egressProxyURL(k.ControlURL, sessionID, job.AgentToken)
	controlHost := controlHostname(k.ControlURL)
	if controlHost == "" {
		controlHost = "control-plane"
	}

	env := []any{
		kubeEnv("AGENT_PLATFORM_SESSION_ID", sessionID),
		kubeEnv("AGENT_PLATFORM_AGENT_TOKEN", job.AgentToken),
		kubeEnv("AGENT_PLATFORM_AGENT_URL",
			strings.TrimRight(k.ControlURL, "/")+"/agent/v1/sessions/"+sessionID+"/connect"),
		kubeEnv("AGENT_PLATFORM_MODEL_URL",
			modelControlURL(k.ControlURL)+"/agent/v1/sessions/"+sessionID+"/models"),
		kubeEnv("AGENT_PLATFORM_SESSION_INPUT", string(job.Session.Input)),
		// TRACEPARENT is the conventional name for trace context in a process
		// environment. Empty when tracing is off, which the SDK treats as absent.
		kubeEnv("TRACEPARENT", job.TraceContext),
		kubeEnv("HTTP_PROXY", proxyURL),
		kubeEnv("HTTPS_PROXY", proxyURL),
		kubeEnv("http_proxy", proxyURL),
		kubeEnv("https_proxy", proxyURL),
		kubeEnv("NO_PROXY", controlHost+",localhost,127.0.0.1"),
		kubeEnv("no_proxy", controlHost+",localhost,127.0.0.1"),
	}
	if job.Checkpoint != nil {
		env = append(env,
			kubeEnv("AGENT_PLATFORM_CHECKPOINT_ID", job.Checkpoint.ID),
			kubeEnv("AGENT_PLATFORM_CHECKPOINT_PATH", checkpointPath),
			kubeEnv("AGENT_PLATFORM_CHECKPOINT_FORMAT", job.Checkpoint.Format),
			kubeEnv("AGENT_PLATFORM_CHECKPOINT_SHA256", job.Checkpoint.SHA256),
		)
	}

	mounts := []any{
		map[string]any{"name": "workspace", "mountPath": "/workspace"},
		map[string]any{"name": "tmp", "mountPath": "/tmp"},
	}
	volumes := []any{
		map[string]any{"name": "workspace", "emptyDir": map[string]any{}},
		map[string]any{"name": "tmp", "emptyDir": map[string]any{"medium": "Memory"}},
	}
	if hasSecret {
		mounts = append(mounts, map[string]any{
			"name": "session-secrets", "mountPath": secretMountPath, "readOnly": true,
		})
		volumes = append(volumes, map[string]any{
			"name": "session-secrets",
			"secret": map[string]any{
				"secretName":  secretName(sessionID),
				"defaultMode": 0o400,
			},
		})
	}

	container := map[string]any{
		"name":            agentContainerName,
		"image":           manifest.Runtime.Image,
		"imagePullPolicy": "IfNotPresent",
		"env":             env,
		"volumeMounts":    mounts,
		"resources": map[string]any{
			"limits": map[string]any{
				"cpu":    strconv.FormatFloat(manifest.Runtime.Resources.CPUs, 'f', -1, 64),
				"memory": fmt.Sprintf("%dMi", manifest.Runtime.Resources.MemoryMB),
			},
		},
		"securityContext": map[string]any{
			"readOnlyRootFilesystem":   true,
			"allowPrivilegeEscalation": false,
			"privileged":               false,
			"capabilities":             map[string]any{"drop": []string{"ALL"}},
		},
	}
	if len(manifest.Runtime.Command) > 0 {
		container["command"] = manifest.Runtime.Command
	}

	podSecurity := map[string]any{
		"runAsNonRoot":   true,
		"seccompProfile": map[string]any{"type": "RuntimeDefault"},
	}
	if user, group, ok := splitRuntimeUser(manifest.Runtime.User); ok {
		podSecurity["runAsUser"] = user
		podSecurity["runAsGroup"] = group
		// The workspace volume has to be writable by the Agent's group.
		podSecurity["fsGroup"] = group
	}

	spec := map[string]any{
		"restartPolicy": "Never",
		// An Agent is untrusted; a projected service account token would be a
		// credential for the cluster API.
		"automountServiceAccountToken": false,
		"enableServiceLinks":           false,
		"securityContext":              podSecurity,
		"containers":                   []any{container},
		"volumes":                      volumes,
	}
	if manifest.Runtime.TimeoutSecs > 0 {
		spec["activeDeadlineSeconds"] = manifest.Runtime.TimeoutSecs
	}
	if job.Checkpoint != nil {
		spec["initContainers"] = []any{k.checkpointInitContainer(sessionID, job)}
	}

	return map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":      podName(sessionID),
			"namespace": k.client.namespace,
			"labels":    sessionLabels(sessionID),
		},
		"spec": spec,
	}
}

// checkpointInitContainer fetches the restored checkpoint into the workspace.
//
// It streams from the Control Plane rather than carrying the bytes in a Secret,
// which would cap the checkpoint at Kubernetes' 1 MB object limit. The digest
// is re-checked here so a truncated transfer fails the Pod instead of handing
// the Agent a partial file.
func (k *Kubernetes) checkpointInitContainer(sessionID string, job domain.RuntimeJob) map[string]any {
	script := `set -eu
mkdir -p "$(dirname "$CHECKPOINT_PATH")"
wget -q --header="Authorization: Bearer $AGENT_PLATFORM_AGENT_TOKEN" \
  -O "$CHECKPOINT_PATH" "$CHECKPOINT_URL"
echo "$AGENT_PLATFORM_CHECKPOINT_SHA256  $CHECKPOINT_PATH" | sha256sum -c -
chmod 0400 "$CHECKPOINT_PATH"`
	return map[string]any{
		"name":            "restore-checkpoint",
		"image":           k.CheckpointImage,
		"imagePullPolicy": "IfNotPresent",
		"command":         []string{"sh", "-c", script},
		"env": []any{
			kubeEnv("CHECKPOINT_PATH", checkpointPath),
			kubeEnv("CHECKPOINT_URL",
				modelControlURL(k.ControlURL)+"/agent/v1/sessions/"+sessionID+"/checkpoint"),
			kubeEnv("AGENT_PLATFORM_AGENT_TOKEN", job.AgentToken),
			kubeEnv("AGENT_PLATFORM_CHECKPOINT_SHA256", job.Checkpoint.SHA256),
		},
		"volumeMounts": []any{
			map[string]any{"name": "workspace", "mountPath": "/workspace"},
		},
		"securityContext": map[string]any{
			"readOnlyRootFilesystem":   true,
			"allowPrivilegeEscalation": false,
			"capabilities":             map[string]any{"drop": []string{"ALL"}},
		},
	}
}

// splitRuntimeUser reads the Manifest's "uid:gid" runtime user.
func splitRuntimeUser(value string) (int64, int64, bool) {
	if value == "" {
		return 0, 0, false
	}
	user, group, found := strings.Cut(value, ":")
	uid, err := strconv.ParseInt(user, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	gid := uid
	if found {
		if parsed, err := strconv.ParseInt(group, 10, 64); err == nil {
			gid = parsed
		}
	}
	return uid, gid, true
}

func kubeEnv(name, value string) map[string]any {
	return map[string]any{"name": name, "value": value}
}

// Launch is a no-op: creating a Pod already schedules it.
func (k *Kubernetes) Launch(context.Context, string) error { return nil }

func (k *Kubernetes) Inspect(ctx context.Context, sessionID string) (ContainerState, error) {
	status, err := k.client.getPod(ctx, podName(sessionID))
	if err != nil {
		if isNotFound(err) {
			return ContainerState{}, ErrContainerNotFound
		}
		return ContainerState{}, err
	}
	state := ContainerState{}
	switch status.Phase {
	case "Pending":
		state.Status = "created"
	case "Running":
		state.Status, state.Running = "running", true
	case "Succeeded":
		state.Status = "exited"
	case "Failed":
		state.Status = "exited"
	default:
		state.Status = "created"
	}
	if code, done := status.exitCode(); done {
		state.Status, state.Running, state.ExitCode = "exited", false, code
	}
	return state, nil
}

// Pause stops every process in the Agent container.
//
// Kubernetes has no equivalent of Docker's cgroup freezer, so this signals
// instead: SIGSTOP to every process in the container's PID namespace, which is
// what a freeze amounts to from the Agent's point of view. Resume sends
// SIGCONT.
//
// It walks /proc rather than using kill -1 so the helper shell does not stop
// itself before it has finished signalling the rest. The cost is a dependency
// on the Agent image: it needs a shell and /proc, which a distroless image does
// not have. A pause against such an image fails, and the worker reports that
// rather than leaving the Session waiting in `pausing`.
func (k *Kubernetes) Pause(ctx context.Context, sessionID string) error {
	return k.signalAgentProcesses(ctx, sessionID, "STOP")
}

func (k *Kubernetes) Resume(ctx context.Context, sessionID string) error {
	return k.signalAgentProcesses(ctx, sessionID, "CONT")
}

func (k *Kubernetes) signalAgentProcesses(ctx context.Context, sessionID, signal string) error {
	script := `set -eu
for entry in /proc/[0-9]*; do
  pid="${entry#/proc/}"
  [ "$pid" = "$$" ] && continue
  kill -` + signal + ` "$pid" 2>/dev/null || true
done`
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	err := k.client.execIn(ctx, podName(sessionID), agentContainerName, []string{"sh", "-c", script})
	if err != nil {
		return fmt.Errorf("signal %s to the Agent container: %w", signal, err)
	}
	return nil
}

func (k *Kubernetes) Stop(ctx context.Context, sessionID string, graceSeconds int) error {
	err := k.client.deletePod(ctx, podName(sessionID), graceSeconds)
	if isNotFound(err) {
		return nil
	}
	return err
}

// Wait polls until the Agent container reports an exit code. The Pod spec sets
// activeDeadlineSeconds from the Manifest timeout, so a runaway Agent is
// stopped by the cluster even if the worker is not watching.
func (k *Kubernetes) Wait(ctx context.Context, sessionID string) (int, error) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		status, err := k.client.getPod(ctx, podName(sessionID))
		if err != nil {
			if isNotFound(err) {
				return -1, ErrContainerNotFound
			}
			return -1, err
		}
		if code, done := status.exitCode(); done {
			return code, nil
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return -1, ctx.Err()
		}
	}
}

func (k *Kubernetes) Cleanup(ctx context.Context, sessionID string) {
	if err := k.client.deletePod(ctx, podName(sessionID), 0); err != nil && !isNotFound(err) {
		// Best effort, matching the Docker runtime.
		_ = err
	}
	if err := k.client.deleteSecret(ctx, secretName(sessionID)); err != nil && !isNotFound(err) {
		_ = err
	}
}

func toolPodName(execID string) string { return "agent-platform-mcp-" + execID }

// RunStdioTool executes one MCP tools/call in a throwaway Pod.
//
// The Pod is created with stdin open, attached over the channel protocol, fed
// the MCP handshake, and deleted afterwards. As with the Docker runtime each
// call gets its own workload, so no state crosses an approval boundary.
func (k *Kubernetes) RunStdioTool(ctx context.Context, call StdioToolCall, limits StdioLimits) (json.RawMessage, error) {
	if strings.TrimSpace(call.Image) == "" || len(call.Command) == 0 {
		return nil, errors.New("stdio MCP server is missing its image or command")
	}
	limits = limits.withDefaults()
	timeout := time.Duration(call.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	name := toolPodName(call.ID)
	// A pod left by an earlier attempt would make creation conflict.
	_ = k.client.deletePod(context.WithoutCancel(ctx), name, 0)
	if err := k.client.createPod(ctx, k.toolPodSpec(call, limits)); err != nil {
		return nil, fmt.Errorf("create stdio MCP pod: %w", err)
	}
	defer func() {
		_ = k.client.deletePod(context.WithoutCancel(ctx), name, 0)
	}()

	if err := k.waitForToolPod(ctx, name); err != nil {
		return nil, err
	}
	session, err := k.client.attachTo(ctx, name, toolContainerName)
	if err != nil {
		return nil, err
	}
	defer session.Close()

	for _, message := range mcpHandshake(call) {
		if err := session.WriteStdin(ctx, append(message, '\n')); err != nil {
			return nil, fmt.Errorf("write to the stdio MCP server: %w", err)
		}
	}

	var response json.RawMessage
	stderr, err := session.ReadStdoutLines(ctx, func(line []byte) bool {
		if matched, ok := matchRPCID(line, call.RequestID); ok {
			response = matched
			return true
		}
		return false
	})
	if response != nil {
		return response, nil
	}
	if ctx.Err() != nil {
		return nil, errors.New("stdio MCP server did not answer before the timeout")
	}
	if detail := strings.TrimSpace(stderr); detail != "" {
		return nil, fmt.Errorf("stdio MCP server exited without answering: %s", truncate(detail, 500))
	}
	if err != nil {
		return nil, fmt.Errorf("stdio MCP server exited without answering: %w", err)
	}
	return nil, errors.New("stdio MCP server exited without answering")
}

// waitForToolPod blocks until the container is running, because attaching to a
// pending pod fails.
func (k *Kubernetes) waitForToolPod(ctx context.Context, name string) error {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		status, err := k.client.getPod(ctx, name)
		if err != nil {
			return fmt.Errorf("read the stdio MCP pod: %w", err)
		}
		switch status.Phase {
		case "Running":
			return nil
		case "Failed", "Succeeded":
			// Exiting before we attached means it never saw a request.
			return errors.New("the stdio MCP server exited before it could be attached")
		}
		for _, container := range status.ContainerStatuses {
			if waiting := container.State.Waiting; waiting != nil &&
				(waiting.Reason == "ImagePullBackOff" || waiting.Reason == "ErrImagePull" ||
					waiting.Reason == "CreateContainerConfigError") {
				return fmt.Errorf("the stdio MCP image could not be started: %s", waiting.Reason)
			}
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return errors.New("the stdio MCP server did not start before the timeout")
		}
	}
}

func (k *Kubernetes) toolPodSpec(call StdioToolCall, limits StdioLimits) map[string]any {
	proxyURL := egressProxyURL(k.ControlURL, call.SessionID, call.ProxyToken)
	controlHost := controlHostname(k.ControlURL)
	if controlHost == "" {
		controlHost = "control-plane"
	}
	env := []any{
		kubeEnv("HTTP_PROXY", proxyURL),
		kubeEnv("HTTPS_PROXY", proxyURL),
		kubeEnv("http_proxy", proxyURL),
		kubeEnv("https_proxy", proxyURL),
		kubeEnv("NO_PROXY", controlHost+",localhost,127.0.0.1"),
		kubeEnv("no_proxy", controlHost+",localhost,127.0.0.1"),
	}
	// Sorted so the spec is deterministic and testable. Values travel in the
	// environment, never the command line, so they stay out of process lists.
	names := make([]string, 0, len(call.Env))
	for key := range call.Env {
		names = append(names, key)
	}
	sort.Strings(names)
	for _, key := range names {
		env = append(env, kubeEnv(key, call.Env[key]))
	}

	labels := sessionLabels(call.SessionID)
	labels["agent-platform/mcp-server-id"] = call.ServerID

	return map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":      toolPodName(call.ID),
			"namespace": k.client.namespace,
			"labels":    labels,
		},
		"spec": map[string]any{
			"restartPolicy":                "Never",
			"automountServiceAccountToken": false,
			"enableServiceLinks":           false,
			"containers": []any{map[string]any{
				"name":            toolContainerName,
				"image":           call.Image,
				"imagePullPolicy": "IfNotPresent",
				"command":         call.Command,
				"env":             env,
				// The attach stream needs an open stdin; stdinOnce would close
				// the container's stdin as soon as the first attach detaches.
				"stdin":     true,
				"stdinOnce": false,
				"tty":       false,
				"volumeMounts": []any{
					map[string]any{"name": "tmp", "mountPath": "/tmp"},
				},
				"resources": map[string]any{
					"limits": map[string]any{
						"cpu":    strconv.FormatFloat(limits.CPUs, 'f', -1, 64),
						"memory": fmt.Sprintf("%dMi", limits.MemoryMB),
					},
				},
				// The Manifest describes Agents, not MCP servers, so the image's
				// own user applies here exactly as it does under Docker.
				"securityContext": map[string]any{
					"readOnlyRootFilesystem":   true,
					"allowPrivilegeEscalation": false,
					"privileged":               false,
					"capabilities":             map[string]any{"drop": []string{"ALL"}},
				},
			}},
			"volumes": []any{
				map[string]any{"name": "tmp", "emptyDir": map[string]any{"medium": "Memory"}},
			},
		},
	}
}
