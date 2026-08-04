package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bjo4/multiplayer-agents/internal/domain"
	"github.com/bjo4/multiplayer-agents/internal/metrics"
	"github.com/bjo4/multiplayer-agents/internal/tracing"
	"github.com/bjo4/multiplayer-agents/internal/worker"
	"github.com/google/uuid"
)

type settings struct {
	ControlPlaneURL string
	AgentControlURL string
	WorkerToken     string
	WorkerID        string
	RunnerID        string
	MetricsAddress  string
	Tracing         tracing.Config
	RuntimeNetwork  string
	DockerBinary    string
	Provider        string
	Kubernetes      worker.KubernetesConfig
	PollInterval    time.Duration
	HeartbeatEvery  time.Duration
	LeaseSeconds    int
	MaxConcurrent   int
	StdioLimits     worker.StdioLimits
}

func loadSettings() settings {
	concurrent, _ := strconv.Atoi(env("MAX_CONCURRENT_SESSIONS", "4"))
	if concurrent <= 0 {
		concurrent = 1
	}
	return settings{
		ControlPlaneURL: env("CONTROL_PLANE_URL", "http://localhost:8080"),
		AgentControlURL: env("AGENT_CONTROL_URL", "ws://host.docker.internal:8080"),
		WorkerToken:     env("WORKER_TOKEN", "development-worker-token"),
		WorkerID:        env("WORKER_ID", "worker-"+uuid.NewString()),
		RunnerID:        env("RUNNER_ID", "local-docker"),
		MetricsAddress:  envOptional("METRICS_ADDRESS", ":9090"),
		Tracing: tracing.Config{
			// The OpenTelemetry variable names, so an operator configures the
			// Worker and the Control Plane the same way.
			Endpoint:    strings.TrimRight(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"), "/"),
			ServiceName: env("OTEL_SERVICE_NAME", "agent-platform-runtime-worker"),
			SampleRatio: envRatio("OTEL_TRACES_SAMPLER_ARG", 1),
		},
		RuntimeNetwork: env("RUNTIME_NETWORK", "agent-platform-runtime"),
		DockerBinary:   env("DOCKER_BINARY", "docker"),
		Provider:       strings.ToLower(env("RUNTIME_PROVIDER", "docker")),
		Kubernetes: worker.KubernetesConfig{
			APIURL:             os.Getenv("KUBERNETES_API_URL"),
			Token:              os.Getenv("KUBERNETES_TOKEN"),
			CACert:             []byte(os.Getenv("KUBERNETES_CA_CERT")),
			Namespace:          os.Getenv("RUNTIME_NAMESPACE"),
			InsecureSkipVerify: envBoolean("KUBERNETES_INSECURE_SKIP_VERIFY", false),
		},
		PollInterval:   2 * time.Second,
		HeartbeatEvery: 5 * time.Second,
		LeaseSeconds:   20,
		MaxConcurrent:  concurrent,
		// MCP servers are not described by an Agent Manifest, so the runner
		// applies its own ceiling to their containers.
		StdioLimits: worker.StdioLimits{
			MemoryMB:  envInt("MCP_STDIO_MEMORY_MB", 256),
			CPUs:      envFloat("MCP_STDIO_CPUS", 0.5),
			PIDsLimit: envInt("MCP_STDIO_PIDS_LIMIT", 128),
		},
	}
}

func envInt(key string, fallback int) int {
	if value, err := strconv.Atoi(os.Getenv(key)); err == nil && value > 0 {
		return value
	}
	return fallback
}

// envRatio is separate from envFloat because zero is a meaningful sampling
// ratio — sample nothing — while envFloat's callers treat it as unset.
func envRatio(key string, fallback float64) float64 {
	value := os.Getenv(key)
	if value == "" {
		return fallback
	}
	parsed, err := strconv.ParseFloat(value, 64)
	if err != nil || parsed < 0 || parsed > 1 {
		return fallback
	}
	return parsed
}

func envFloat(key string, fallback float64) float64 {
	if value, err := strconv.ParseFloat(os.Getenv(key), 64); err == nil && value > 0 {
		return value
	}
	return fallback
}

func envBoolean(key string, fallback bool) bool {
	value, err := strconv.ParseBool(os.Getenv(key))
	if err != nil {
		return fallback
	}
	return value
}

// envOptional tells an unset variable apart from one deliberately set empty,
// which is how the metrics endpoint is turned off. env cannot: it reads both as
// absent and hands back the fallback, so METRICS_ADDRESS="" would still open a
// port that the deployment asked to close.
func envOptional(key, fallback string) string {
	if value, ok := os.LookupEnv(key); ok {
		return value
	}
	return fallback
}

func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func main() {
	log := slog.New(tracing.WrapLogHandler(slog.NewJSONHandler(os.Stdout, nil)))
	cfg := loadSettings()
	client := worker.NewClient(cfg.ControlPlaneURL, cfg.WorkerToken)
	runtime, err := selectRuntime(cfg, log)
	if err != nil {
		log.Error("initialize runtime provider", "provider", cfg.Provider, "error", err)
		os.Exit(1)
	}
	registry := metrics.NewRegistry()
	metrics.AddGoRuntimeCollector(registry)
	recorder := worker.NewMetrics(registry, cfg.RunnerID)
	tracer := tracing.New(cfg.Tracing, log)
	metricsServer := metrics.Serve(cfg.MetricsAddress, registry, log)

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	defer func() {
		shutdownCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		metrics.Shutdown(shutdownCtx, metricsServer)
		tracer.Shutdown(shutdownCtx)
	}()
	semaphore := make(chan struct{}, cfg.MaxConcurrent)
	log.Info("runtime worker started", "workerId", cfg.WorkerID, "runnerId", cfg.RunnerID,
		"provider", cfg.Provider, "maxConcurrent", cfg.MaxConcurrent)
	go heartbeat(ctx, log, client, cfg)
	go mcpToolLoop(ctx, log, client, runtime, cfg, recorder, tracer)
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		if len(semaphore) == cap(semaphore) {
			time.Sleep(cfg.PollInterval)
			continue
		}
		job, err := client.Recover(ctx, cfg.WorkerID, cfg.RunnerID, cfg.LeaseSeconds)
		if errors.Is(err, worker.ErrNoJob) {
			job, err = client.Claim(ctx, cfg.WorkerID, cfg.RunnerID, cfg.LeaseSeconds)
		}
		if errors.Is(err, worker.ErrNoJob) {
			recorder.Claimed("empty")
			time.Sleep(cfg.PollInterval)
			continue
		}
		if err != nil {
			// A Worker that cannot reach the Control Plane looks identical to an
			// idle one in the logs, so the two poll outcomes are counted apart.
			recorder.Claimed("error")
			log.Warn("claim runtime job", "error", err)
			time.Sleep(cfg.PollInterval)
			continue
		}
		recorder.Claimed("claimed")
		semaphore <- struct{}{}
		go func() {
			defer func() { <-semaphore }()
			if job.Recovered {
				recoverJob(ctx, log, client, runtime, cfg, job, recorder)
			} else {
				runJob(ctx, log, client, runtime, cfg, job, recorder, tracer)
			}
		}()
	}
}

// selectRuntime builds the configured execution backend. The Agent Protocol is
// identical either way; only where the workload runs differs.
func selectRuntime(cfg settings, log *slog.Logger) (worker.Runtime, error) {
	switch cfg.Provider {
	case "", "docker":
		return worker.Docker{
			Binary: cfg.DockerBinary, RuntimeNetwork: cfg.RuntimeNetwork,
			ControlURL: cfg.AgentControlURL,
			InitImage:  env("RUNTIME_INIT_IMAGE", "alpine:3.22"),
		}, nil
	case "kubernetes":
		runtime, err := worker.NewKubernetes(cfg.Kubernetes, cfg.AgentControlURL)
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := runtime.EnsureNetworkPolicy(ctx); err != nil {
			// Not fatal: the cluster may forbid writing policy, and the Manifest
			// allowlist still governs traffic that goes through the proxy.
			log.Warn("could not write the Agent egress NetworkPolicy",
				"namespace", runtime.Namespace(), "error", err)
		}
		log.Info("kubernetes runtime selected", "namespace", runtime.Namespace())
		return runtime, nil
	default:
		return nil, fmt.Errorf("unknown RUNTIME_PROVIDER %q", cfg.Provider)
	}
}

func heartbeat(ctx context.Context, log *slog.Logger, client *worker.Client, cfg settings) {
	ticker := time.NewTicker(cfg.HeartbeatEvery)
	defer ticker.Stop()
	for {
		if err := client.Heartbeat(ctx, cfg.WorkerID, cfg.RunnerID, cfg.LeaseSeconds); err != nil && ctx.Err() == nil {
			log.Warn("renew runtime leases", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// mcpToolLoop runs stdio MCP tool calls that the Control Plane has authorized
// for Sessions this Worker owns. The Control Plane holds every decrypted tenant
// secret, so it delegates process execution here rather than spawning an
// administrator-supplied command itself.
func mcpToolLoop(ctx context.Context, log *slog.Logger, client *worker.Client, runtime worker.Runtime, cfg settings, recorder *worker.Metrics, tracer *tracing.Tracer) {
	for {
		if ctx.Err() != nil {
			return
		}
		call, err := client.ClaimMCPExec(ctx, cfg.WorkerID)
		if errors.Is(err, worker.ErrNoJob) {
			continue
		}
		if err != nil {
			if ctx.Err() == nil {
				log.Warn("claim mcp tool call", "error", err)
				time.Sleep(cfg.PollInterval)
			}
			continue
		}
		go func() {
			entry := log.With("sessionId", call.SessionID, "mcpServerId", call.ServerID, "execId", call.ID)
			// Continues the trace of the Agent request that asked for the tool,
			// which reached this Worker through the queue rather than a header.
			callCtx, span := tracer.Start(
				tracing.ExtractString(ctx, call.TraceContext),
				"mcp.stdio.run", tracing.KindConsumer,
				tracing.String("agent_platform.session.id", call.SessionID),
				tracing.String("mcp.server.id", call.ServerID))
			started := time.Now()
			response, runErr := runtime.RunStdioTool(callCtx, call, cfg.StdioLimits)
			span.RecordError(runErr)
			span.End()
			recorder.StdioCall(time.Since(started), runErr)
			if runErr != nil {
				entry.Warn("stdio mcp tool call failed", "error", runErr)
			} else {
				entry.Info("stdio mcp tool call completed")
			}
			// Report on a detached context so a shutdown mid-call still frees
			// the waiting Agent request instead of leaving it to time out.
			reportCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			defer cancel()
			if err := client.CompleteMCPExec(reportCtx, call.ID, response, runErr); err != nil {
				entry.Warn("report mcp tool result", "error", err)
			}
		}()
	}
}

func runJob(parent context.Context, log *slog.Logger, client *worker.Client, runtime worker.Runtime, cfg settings, job domain.RuntimeJob, recorder *worker.Metrics, tracer *tracing.Tracer) {
	sessionID := job.Session.ID
	timeout := time.Duration(job.Agent.Manifest.Runtime.TimeoutSecs) * time.Second
	// The job arrived by polling, so its trace context comes from the row
	// rather than a header: this span is what joins the time a Session spent
	// queued to the request that created it.
	parent = tracing.ExtractString(parent, job.TraceContext)
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	startCtx, startSpan := tracer.Start(ctx, "session.start", tracing.KindConsumer,
		tracing.String("agent_platform.session.id", sessionID),
		tracing.String("agent_platform.agent.name", job.Agent.Name),
		tracing.String("agent_platform.runner.id", cfg.RunnerID))
	defer startSpan.End()
	ctx = startCtx
	log = log.With("sessionId", sessionID, "agent", job.Agent.Name)
	// Measured across prepare and launch together, because that whole span is
	// what a user waits through before an Agent does anything.
	started := time.Now()
	containerID, err := runtime.Start(ctx, job)
	if err != nil {
		recorder.SessionStarted(time.Since(started), err)
		startSpan.RecordError(err)
		log.Error("start agent container", "error", err)
		_, _ = client.State(parent, sessionID, cfg.WorkerID, domain.SessionFailed, err.Error())
		runtime.Cleanup(context.Background(), sessionID)
		return
	}
	log.Info("agent container prepared", "containerId", containerID)
	if _, err := client.State(ctx, sessionID, cfg.WorkerID, domain.SessionRunning, "Agent container prepared."); err != nil {
		recorder.SessionStarted(time.Since(started), err)
		startSpan.RecordError(err)
		log.Error("mark session running", "error", err)
		runtime.Cleanup(context.Background(), sessionID)
		return
	}
	if err := runtime.Launch(ctx, sessionID); err != nil {
		recorder.SessionStarted(time.Since(started), err)
		startSpan.RecordError(err)
		log.Error("launch agent container", "error", err)
		_, _ = client.State(context.Background(), sessionID, cfg.WorkerID, domain.SessionFailed, err.Error())
		runtime.Cleanup(context.Background(), sessionID)
		return
	}
	recorder.SessionStarted(time.Since(started), nil)
	log.Info("agent container started", "containerId", containerID)
	// Supervision lasts as long as the Agent does; keeping the start span open
	// for it would make every Session one span the width of its own lifetime.
	startSpan.End()
	monitorJob(parent, ctx, log, client, runtime, cfg, job, false, recorder)
}

func recoverJob(parent context.Context, log *slog.Logger, client *worker.Client, runtime worker.Runtime, cfg settings, job domain.RuntimeJob, recorder *worker.Metrics) {
	sessionID := job.Session.ID
	timeout := time.Duration(job.Agent.Manifest.Runtime.TimeoutSecs) * time.Second
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	log = log.With("sessionId", sessionID, "agent", job.Agent.Name)
	state, err := runtime.Inspect(ctx, sessionID)
	if errors.Is(err, worker.ErrContainerNotFound) {
		recorder.Recovered("missing")
		log.Warn("recovered session has no container; requeueing")
		if _, requeueErr := client.Requeue(ctx, sessionID, cfg.WorkerID, "Runtime container was missing after worker recovery."); requeueErr != nil {
			log.Error("requeue recovered session", "error", requeueErr)
		}
		return
	}
	if err != nil {
		recorder.Recovered("error")
		log.Error("inspect recovered container", "error", err)
		return
	}
	// The container state found on adoption is the whole story of what a Worker
	// restart cost, so it is recorded as the recovery outcome.
	recorder.Recovered(state.Status)
	log.Info("recovered agent container", "containerState", state.Status)
	switch state.Status {
	case "created":
		current, getErr := client.Session(ctx, sessionID)
		if getErr != nil {
			log.Error("read recovered session", "error", getErr)
			return
		}
		if current.State != domain.SessionRunning {
			if _, err := client.State(ctx, sessionID, cfg.WorkerID, domain.SessionRunning, "Recovered prepared Agent container."); err != nil {
				log.Error("mark recovered session running", "error", err)
				return
			}
		}
		if err := runtime.Launch(ctx, sessionID); err != nil {
			log.Error("launch recovered container", "error", err)
			return
		}
		monitorJob(parent, ctx, log, client, runtime, cfg, job, false, recorder)
	case "running":
		monitorJob(parent, ctx, log, client, runtime, cfg, job, false, recorder)
	case "paused":
		monitorJob(parent, ctx, log, client, runtime, cfg, job, true, recorder)
	case "exited", "dead":
		current, getErr := client.Session(ctx, sessionID)
		if getErr != nil || current.State.Terminal() {
			runtime.Cleanup(context.Background(), sessionID)
			return
		}
		target := domain.SessionFailed
		message := fmt.Sprintf("Recovered Agent process had exited with code %d.", state.ExitCode)
		if state.ExitCode == 0 && current.State == domain.SessionRunning {
			target = domain.SessionSucceeded
		}
		_, _ = client.State(context.Background(), sessionID, cfg.WorkerID, target, message)
		runtime.Cleanup(context.Background(), sessionID)
	default:
		log.Error("unsupported recovered container state", "state", state.Status)
	}
}

// monitorJob supervises a running Agent container until it exits. ctx carries
// the Manifest runtime timeout and is derived from parent, which is cancelled
// when the Worker itself is asked to shut down. The two cancellations mean
// opposite things, so they must be told apart before touching the container.
func monitorJob(parent, ctx context.Context, log *slog.Logger, client *worker.Client, runtime worker.Runtime, cfg settings, job domain.RuntimeJob, paused bool, recorder *worker.Metrics) {
	sessionID := job.Session.ID
	// The gauge counts what this Worker would drop if it died, so supervision is
	// bracketed around every way out of the loop below rather than the happy one.
	outcome := "unknown"
	recorder.SessionSupervised()
	defer func() { recorder.SessionReleased(outcome) }()
	exit := make(chan struct {
		code int
		err  error
	}, 1)
	go func() {
		code, err := runtime.Wait(ctx, sessionID)
		exit <- struct {
			code int
			err  error
		}{code, err}
	}()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			if parent.Err() != nil {
				// The Worker is shutting down rather than timing the Agent out.
				// Leave the container running and the Session non-terminal so a
				// replacement Worker on the same Runner adopts it once the lease
				// expires. Stopping it here would defeat runtime recovery.
				outcome = "handed-back"
				log.Info("worker shutting down; leaving container for runtime recovery")
				return
			}
			current, err := client.Session(context.Background(), sessionID)
			if err == nil && current.WorkerID != cfg.WorkerID {
				outcome = "ownership-lost"
				log.Info("runtime ownership lost; leaving container to replacement worker")
				return
			}
			outcome = "timeout"
			_ = runtime.Stop(context.Background(), sessionID, 3)
			if err == nil && !current.State.Terminal() {
				_, _ = client.State(context.Background(), sessionID, cfg.WorkerID, domain.SessionFailed, "Runtime timeout exceeded.")
			}
			runtime.Cleanup(context.Background(), sessionID)
			return
		case result := <-exit:
			current, getErr := client.Session(context.Background(), sessionID)
			if getErr == nil && current.WorkerID != cfg.WorkerID {
				outcome = "ownership-lost"
				log.Info("runtime ownership lost; replacement worker will reconcile exit")
				return
			}
			outcome = "succeeded"
			if result.err != nil || result.code != 0 {
				outcome = "failed"
			}
			if getErr == nil && !current.State.Terminal() {
				state := domain.SessionSucceeded
				message := "Agent process exited successfully."
				if result.err != nil || result.code != 0 {
					state = domain.SessionFailed
					message = fmt.Sprintf("Agent process exited with code %d: %v", result.code, result.err)
				}
				_, _ = client.State(context.Background(), sessionID, cfg.WorkerID, state, message)
			}
			runtime.Cleanup(context.Background(), sessionID)
			return
		case <-ticker.C:
			current, err := client.Session(ctx, sessionID)
			if err != nil {
				continue
			}
			if current.WorkerID != cfg.WorkerID {
				outcome = "ownership-lost"
				log.Info("runtime ownership lost; stopping local supervision")
				return
			}
			switch current.State {
			case domain.SessionPausing:
				// A runtime that cannot freeze a workload must say so. Ignoring
				// the request would leave the Session waiting in `pausing` for a
				// state it can never reach.
				if !runtime.Capabilities().Pause {
					_, _ = client.State(ctx, sessionID, cfg.WorkerID, domain.SessionRunning,
						"This runtime cannot pause an Agent; the Session is still running.")
					continue
				}
				if !paused && runtime.Pause(ctx, sessionID) == nil {
					paused = true
					_, _ = client.State(ctx, sessionID, cfg.WorkerID, domain.SessionPaused, "Agent container paused.")
				}
			case domain.SessionRunning:
				if paused && runtime.Resume(ctx, sessionID) == nil {
					paused = false
				}
			case domain.SessionCancelling:
				if paused {
					_ = runtime.Resume(ctx, sessionID)
				}
				_ = runtime.Stop(ctx, sessionID, 10)
				_, _ = client.State(context.Background(), sessionID, cfg.WorkerID, domain.SessionCancelled, "Agent container cancelled.")
			}
		}
	}
}
