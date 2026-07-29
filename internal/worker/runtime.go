package worker

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/bjo4/multiplayer-agents/internal/domain"
)

// ErrContainerNotFound reports that a Session's workload is gone, which the
// worker treats as "requeue this Session" rather than "fail it".
var ErrContainerNotFound = errors.New("agent workload not found")

// ErrUnsupported reports an operation this runtime cannot perform. It is
// deliberately distinct from a failure: the caller should tell the user the
// runtime does not do this, not that something went wrong.
var ErrUnsupported = errors.New("unsupported by this runtime")

// ContainerState is the runtime-independent view of an Agent workload.
//
// Status uses the Docker vocabulary because that is what the Session recovery
// logic already speaks: "created", "running", "paused", "exited", "dead".
type ContainerState struct {
	Status   string `json:"Status"`
	Running  bool   `json:"Running"`
	Paused   bool   `json:"Paused"`
	ExitCode int    `json:"ExitCode"`
}

// Capabilities describes what a runtime can actually do. The worker consults
// this instead of assuming every runtime matches Docker, so an unsupported
// control is refused visibly rather than leaving a Session stuck.
type Capabilities struct {
	// Pause reports whether the workload can be frozen and resumed in place.
	// Kubernetes has no equivalent of the cgroup freezer.
	Pause bool
	// StdioTools reports whether stdio MCP servers can be executed, which
	// needs an attached stdin and stdout on a throwaway workload.
	StdioTools bool
}

// Runtime executes and supervises Agent workloads for a Session.
//
// The seam exists so the platform is not welded to Docker: a Kubernetes
// backend implements it today, and a VM-grade sandbox such as gVisor, Kata, or
// Firecracker would implement it without touching the Agent Protocol.
type Runtime interface {
	// Start prepares the workload and returns its runtime identifier.
	Start(ctx context.Context, job domain.RuntimeJob) (string, error)
	// Launch begins execution. Runtimes that start on creation no-op here.
	Launch(ctx context.Context, sessionID string) error
	Inspect(ctx context.Context, sessionID string) (ContainerState, error)
	Pause(ctx context.Context, sessionID string) error
	Resume(ctx context.Context, sessionID string) error
	Stop(ctx context.Context, sessionID string, graceSeconds int) error
	// Wait blocks until the workload exits and reports its exit code.
	Wait(ctx context.Context, sessionID string) (int, error)
	// Cleanup removes the workload and everything created alongside it.
	Cleanup(ctx context.Context, sessionID string)
	// RunStdioTool executes one MCP tools/call in a throwaway workload.
	RunStdioTool(ctx context.Context, call StdioToolCall, limits StdioLimits) (json.RawMessage, error)
	Capabilities() Capabilities
}

var (
	_ Runtime = Docker{}
	_ Runtime = (*Kubernetes)(nil)
)
