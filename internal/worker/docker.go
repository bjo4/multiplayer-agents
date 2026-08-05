package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os/exec"
	"strconv"
	"strings"

	"github.com/bjo4/multiplayer-agents/internal/domain"
)

type Docker struct {
	Binary         string
	RuntimeNetwork string
	ControlURL     string
	InitImage      string
}

// Capabilities reports the Docker runtime's full feature set: it freezes
// containers with the cgroup freezer and can attach stdio for MCP tools.
func (d Docker) Capabilities() Capabilities {
	return Capabilities{Pause: true, StdioTools: true}
}

func (d Docker) command(ctx context.Context, args ...string) ([]byte, error) {
	return d.commandInput(ctx, nil, args...)
}

func (d Docker) commandInput(ctx context.Context, input []byte, args ...string) ([]byte, error) {
	binary := d.Binary
	if binary == "" {
		binary = "docker"
	}
	command := exec.CommandContext(ctx, binary, args...)
	if input != nil {
		command.Stdin = strings.NewReader(string(input))
	}
	output, err := command.CombinedOutput()
	if err != nil {
		return output, fmt.Errorf("docker %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return output, nil
}

func containerName(sessionID string) string { return "agent-platform-session-" + sessionID }
func volumeName(sessionID string) string    { return "agent-platform-workspace-" + sessionID }
func secretVolumeName(sessionID string) string {
	return "agent-platform-secrets-" + sessionID
}

func modelControlURL(controlURL string) string {
	parsed, err := url.Parse(strings.TrimRight(controlURL, "/"))
	if err != nil {
		return strings.TrimRight(controlURL, "/")
	}
	switch parsed.Scheme {
	case "ws":
		parsed.Scheme = "http"
	case "wss":
		parsed.Scheme = "https"
	}
	return parsed.String()
}

func controlHostname(controlURL string) string {
	parsed, err := url.Parse(modelControlURL(controlURL))
	if err != nil {
		return ""
	}
	return parsed.Hostname()
}

func egressProxyURL(controlURL, sessionID, token string) string {
	parsed, err := url.Parse(modelControlURL(controlURL))
	if err != nil {
		return ""
	}
	parsed.User = url.UserPassword(sessionID, token)
	return parsed.String()
}

func (d Docker) Start(ctx context.Context, job domain.RuntimeJob) (string, error) {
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
	manifest := job.Agent.Manifest
	name := containerName(job.Session.ID)
	volume := volumeName(job.Session.ID)
	_, _ = d.command(ctx, "rm", "-f", name)
	if _, err := d.command(ctx, "volume", "create", volume); err != nil {
		return "", err
	}
	initImage := d.InitImage
	if initImage == "" {
		initImage = "alpine:3.22"
	}
	owner := manifest.Runtime.User
	if owner == "" {
		owner = "1000:1000"
	} else if !strings.Contains(owner, ":") {
		owner += ":" + owner
	}
	controlHost := "control-plane"
	if parsed, err := url.Parse(modelControlURL(d.ControlURL)); err == nil && parsed.Hostname() != "" {
		controlHost = parsed.Hostname()
	}
	proxyURL := egressProxyURL(d.ControlURL, job.Session.ID, job.AgentToken)
	if _, err := d.command(ctx, "run", "--rm", "--network", "none",
		"--cap-drop", "ALL", "--cap-add", "CHOWN",
		"--mount", "type=volume,src="+volume+",dst=/workspace",
		initImage, "chown", owner, "/workspace"); err != nil {
		return "", fmt.Errorf("initialize workspace volume: %w", err)
	}
	if job.Checkpoint != nil {
		script := `set -eu
mkdir -p /workspace/.agent-platform
cat > /workspace/.agent-platform/checkpoint
chmod 0700 /workspace/.agent-platform
chmod 0400 /workspace/.agent-platform/checkpoint
chown "$OWNER" /workspace/.agent-platform /workspace/.agent-platform/checkpoint`
		if _, err := d.commandInput(ctx, job.Checkpoint.Value,
			"run", "--rm", "--interactive", "--network", "none",
			"--cap-drop", "ALL", "--cap-add", "CHOWN", "--cap-add", "DAC_OVERRIDE",
			"--mount", "type=volume,src="+volume+",dst=/workspace",
			"--env", "OWNER="+owner,
			initImage, "sh", "-c", script); err != nil {
			return "", fmt.Errorf("restore checkpoint: %w", err)
		}
	}
	args := []string{
		"create", "--name", name,
		"--label", "agent-platform.session-id=" + job.Session.ID,
		"--network", d.RuntimeNetwork,
		"--read-only",
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges:true",
		"--pids-limit", strconv.FormatInt(manifest.Runtime.Resources.PIDsLimit, 10),
		"--memory", fmt.Sprintf("%dm", manifest.Runtime.Resources.MemoryMB),
		"--cpus", strconv.FormatFloat(manifest.Runtime.Resources.CPUs, 'f', -1, 64),
		"--tmpfs", "/tmp:rw,noexec,nosuid,size=64m,mode=1777",
		"--mount", "type=volume,src=" + volume + ",dst=/workspace",
		"--env", "AGENT_PLATFORM_SESSION_ID=" + job.Session.ID,
		"--env", "AGENT_PLATFORM_AGENT_TOKEN=" + job.AgentToken,
		"--env", "AGENT_PLATFORM_AGENT_URL=" + strings.TrimRight(d.ControlURL, "/") + "/agent/v1/sessions/" + job.Session.ID + "/connect",
		"--env", "AGENT_PLATFORM_MODEL_URL=" + modelControlURL(d.ControlURL) + "/agent/v1/sessions/" + job.Session.ID + "/models",
		"--env", "AGENT_PLATFORM_SESSION_INPUT=" + string(job.Session.Input),
		// TRACEPARENT is the conventional name for trace context in a process
		// environment. Empty when tracing is off, which the SDK treats as absent.
		"--env", "TRACEPARENT=" + job.TraceContext,
		"--env", "HTTP_PROXY=" + proxyURL,
		"--env", "HTTPS_PROXY=" + proxyURL,
		"--env", "http_proxy=" + proxyURL,
		"--env", "https_proxy=" + proxyURL,
		"--env", "NO_PROXY=" + controlHost + ",localhost,127.0.0.1",
		"--env", "no_proxy=" + controlHost + ",localhost,127.0.0.1",
	}
	if job.Checkpoint != nil {
		args = append(args,
			"--env", "AGENT_PLATFORM_CHECKPOINT_ID="+job.Checkpoint.ID,
			"--env", "AGENT_PLATFORM_CHECKPOINT_PATH=/workspace/.agent-platform/checkpoint",
			"--env", "AGENT_PLATFORM_CHECKPOINT_FORMAT="+job.Checkpoint.Format,
			"--env", "AGENT_PLATFORM_CHECKPOINT_SHA256="+job.Checkpoint.SHA256,
		)
	}
	if len(job.Secrets) > 0 {
		secretVolume := secretVolumeName(job.Session.ID)
		_, _ = d.command(ctx, "volume", "rm", secretVolume)
		if _, err := d.command(ctx, "volume", "create", secretVolume); err != nil {
			return "", fmt.Errorf("create secret volume: %w", err)
		}
		for _, secret := range job.Secrets {
			relative := strings.TrimPrefix(secret.MountPath, "/run/secrets/agent-platform/")
			script := `set -eu
dest="/secrets/$DEST"
mkdir -p "$(dirname "$dest")"
cat > "$dest"
chmod 0400 "$dest"
chown "$OWNER" "$dest"`
			if _, err := d.commandInput(ctx, secret.Value,
				"run", "--rm", "--interactive", "--network", "none",
				"--cap-drop", "ALL", "--cap-add", "CHOWN",
				"--mount", "type=volume,src="+secretVolume+",dst=/secrets",
				"--env", "DEST="+relative, "--env", "OWNER="+owner,
				initImage, "sh", "-c", script); err != nil {
				return "", fmt.Errorf("initialize runtime secret: %w", err)
			}
		}
		args = append(args, "--mount", "type=volume,src="+secretVolume+",dst=/run/secrets/agent-platform,readonly")
	}
	if manifest.Runtime.User != "" {
		args = append(args, "--user", manifest.Runtime.User)
	}
	args = append(args, manifest.Runtime.Image)
	args = append(args, manifest.Runtime.Command...)
	output, err := d.command(ctx, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(output)), nil
}

func (d Docker) Launch(ctx context.Context, sessionID string) error {
	_, err := d.command(ctx, "start", containerName(sessionID))
	return err
}

func (d Docker) Inspect(ctx context.Context, sessionID string) (ContainerState, error) {
	output, err := d.command(ctx, "inspect", "--format", "{{json .State}}", containerName(sessionID))
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no such") {
			return ContainerState{}, ErrContainerNotFound
		}
		return ContainerState{}, err
	}
	var state ContainerState
	if err := json.Unmarshal(output, &state); err != nil {
		return ContainerState{}, fmt.Errorf("decode container state: %w", err)
	}
	return state, nil
}

func (d Docker) Pause(ctx context.Context, sessionID string) error {
	_, err := d.command(ctx, "pause", containerName(sessionID))
	return err
}

func (d Docker) Resume(ctx context.Context, sessionID string) error {
	_, err := d.command(ctx, "unpause", containerName(sessionID))
	return err
}

func (d Docker) Stop(ctx context.Context, sessionID string, graceSeconds int) error {
	_, err := d.command(ctx, "stop", "--time", strconv.Itoa(graceSeconds), containerName(sessionID))
	return err
}

func (d Docker) Wait(ctx context.Context, sessionID string) (int, error) {
	output, err := d.command(ctx, "wait", containerName(sessionID))
	if err != nil {
		return -1, err
	}
	code, err := strconv.Atoi(strings.TrimSpace(string(output)))
	if err != nil {
		return -1, fmt.Errorf("parse docker exit code: %w", err)
	}
	return code, nil
}

func (d Docker) Cleanup(ctx context.Context, sessionID string) {
	_, _ = d.command(ctx, "rm", "-f", containerName(sessionID))
	_, _ = d.command(ctx, "volume", "rm", volumeName(sessionID))
	_, _ = d.command(ctx, "volume", "rm", secretVolumeName(sessionID))
}
