package worker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/bjo4/multiplayer-agents/internal/domain"
)

const (
	agentContainerName = "agent"
	// checkpointLimit is what a Kubernetes Secret can carry. Docker streams the
	// checkpoint through an init container's stdin and has no such ceiling.
	checkpointLimit = 900 << 10
	secretMountPath = "/run/secrets/agent-platform"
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
	return &Kubernetes{client: client, ControlURL: controlURL}, nil
}

func (k *Kubernetes) Namespace() string { return k.client.namespace }

// Capabilities reports what Kubernetes cannot do rather than pretending.
//
// There is no API to freeze a running Pod, so pause and resume are refused.
// stdio MCP servers need an attached stdin and stdout on a throwaway workload,
// which needs the attach subresource; that is not implemented here.
func (k *Kubernetes) Capabilities() Capabilities {
	return Capabilities{Pause: false, StdioTools: false}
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
	if job.Checkpoint != nil {
		if len(job.Checkpoint.Value) > checkpointLimit {
			return "", fmt.Errorf(
				"checkpoint is %d bytes; the Kubernetes runtime carries at most %d",
				len(job.Checkpoint.Value), checkpointLimit)
		}
		data["checkpoint"] = base64.StdEncoding.EncodeToString(job.Checkpoint.Value)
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
			kubeEnv("AGENT_PLATFORM_CHECKPOINT_PATH", "/workspace/.agent-platform/checkpoint"),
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
		spec["initContainers"] = []any{k.checkpointInitContainer(manifest.Runtime.User)}
		volumes = append(volumes, map[string]any{
			"name": "checkpoint",
			"secret": map[string]any{
				"secretName":  secretName(sessionID),
				"defaultMode": 0o400,
				"items":       []any{map[string]any{"key": "checkpoint", "path": "checkpoint"}},
			},
		})
		spec["volumes"] = volumes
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

// checkpointInitContainer copies the restored checkpoint into the workspace,
// mirroring what the Docker runtime does with an init container over stdin.
func (k *Kubernetes) checkpointInitContainer(runtimeUser string) map[string]any {
	return map[string]any{
		"name":  "restore-checkpoint",
		"image": "busybox:1.37",
		"command": []string{"sh", "-c",
			"mkdir -p /workspace/.agent-platform && " +
				"cp /checkpoint/checkpoint /workspace/.agent-platform/checkpoint && " +
				"chmod 0400 /workspace/.agent-platform/checkpoint"},
		"volumeMounts": []any{
			map[string]any{"name": "workspace", "mountPath": "/workspace"},
			map[string]any{"name": "checkpoint", "mountPath": "/checkpoint", "readOnly": true},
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

// Pause and Resume are refused: Kubernetes has no equivalent of the cgroup
// freezer, and silently ignoring the request would leave a Session waiting for
// a state it will never reach.
func (k *Kubernetes) Pause(context.Context, string) error  { return ErrUnsupported }
func (k *Kubernetes) Resume(context.Context, string) error { return ErrUnsupported }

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

// RunStdioTool is not implemented. Executing a stdio MCP server needs an
// attached stdin and stdout on a throwaway workload, which means the attach
// subresource; until that exists, stdio MCP servers are Docker-only.
func (k *Kubernetes) RunStdioTool(context.Context, StdioToolCall, StdioLimits) (json.RawMessage, error) {
	return nil, fmt.Errorf("%w: stdio MCP servers need an attached workload", ErrUnsupported)
}
