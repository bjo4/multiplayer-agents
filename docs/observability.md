# Metrics

Both binaries expose Prometheus metrics at `/metrics`, on a listener of their
own. `METRICS_ADDRESS` sets it and defaults to `:9090`; setting it empty closes
the endpoint.

The endpoint is never mounted on the API port. The API is reachable by tenants,
and the registry carries operational internals — how many organizations are
running Sessions, which routes are being exercised, what the Agent egress policy
is refusing. Keeping it on a separate port means publishing one does not expose
the other, and a test asserts the API port answers `/metrics` with a 404.

There is no client library behind this. The registry is about 250 lines in
`internal/metrics`, for the same reason the Kubernetes runtime provider does not
carry `client-go`: the exposition format is small and stable, and the surface
actually used here is narrow. What that costs is anything the platform does not
need — quantile summaries, exemplars, native histograms, and cross-process
aggregation are all absent.

## Cardinality

Every label value is drawn from a fixed set. Nothing tenant-scoped is ever a
label: no organization, workspace, Session, Agent, or MCP server identifier, and
no egress destination. Those live in the audit log and the Session event stream,
which are the right places to ask "which one", and the wrong shape for a metric.

Two things enforce it rather than leaving it to review. HTTP requests are
labelled with the matched `ServeMux` pattern — `/api/v1/sessions/{sessionID}`,
not the path — and anything unrouted collapses to `route="other"`, so probing
random URLs cannot grow the exporter. Underneath that, every metric is capped at
2000 series; past the cap new label combinations are dropped and counted in
`metrics_series_dropped_total{metric}`. A non-zero value there is a bug in the
instrumentation, not a capacity problem.

## Control Plane

| Metric | Type | Labels |
| --- | --- | --- |
| `http_requests_total` | counter | `route`, `method`, `status` |
| `http_request_duration_seconds` | histogram | `route`, `method` |
| `http_requests_in_flight` | gauge | |
| `http_streams_active` | gauge | `route` |
| `http_stream_duration_seconds` | histogram | `route` |
| `agent_session_transitions_total` | counter | `state` |
| `agent_session_duration_seconds` | histogram | `state` |
| `agent_runtime_jobs_total` | counter | `kind` |
| `agent_egress_requests_total` | counter | `decision`, `method` |
| `model_gateway_requests_total` | counter | `result` |
| `model_gateway_duration_seconds` | histogram | |
| `model_gateway_tokens_total` | counter | `kind` |
| `mcp_tool_calls_total` | counter | `transport`, `result` |
| `mcp_tool_call_duration_seconds` | histogram | `transport` |
| `mcp_stdio_wait_duration_seconds` | histogram | |
| `broker_publishes_total` | counter | `kind`, `result` |
| `broker_deliveries_total` | counter | `kind` |
| `broker_deliveries_dropped_total` | counter | `kind` |
| `broker_decode_failures_total` | counter | `kind` |
| `broker_subscriptions_active` | gauge | `kind` |

The Agent WebSocket and the console's event stream stay open for the length of a
Session. They are counted in `http_requests_total` but kept out of
`http_request_duration_seconds`, because a connection measured in hours would
bury every real latency signal in the same histogram. Their lifetimes are in
`http_stream_duration_seconds` instead.

`agent_session_duration_seconds` measures from creation, not from the start of
execution: time a Session spent queued is time a user waited too.

## Worker

| Metric | Type | Labels |
| --- | --- | --- |
| `agent_session_starts_total` | counter | `runner`, `result` |
| `agent_session_start_duration_seconds` | histogram | `runner` |
| `agent_sessions_active` | gauge | `runner` |
| `agent_session_exits_total` | counter | `runner`, `outcome` |
| `agent_runtime_recoveries_total` | counter | `runner`, `outcome` |
| `agent_runtime_claims_total` | counter | `runner`, `result` |
| `mcp_stdio_executions_total` | counter | `runner`, `result` |
| `mcp_stdio_execution_duration_seconds` | histogram | `runner` |

`runner` is the Runner identity the process serves, which is fixed for its
lifetime. `agent_session_start_duration_seconds` spans preparing and launching
together, including an image pull, because that whole span is what a user waits
through before an Agent does anything.

Both binaries also expose `go_goroutines`, `go_memory_heap_objects_bytes`,
`go_memory_total_bytes`, `go_gc_cycles_total`, and `go_gc_cpu_seconds_total`.

## What to watch

**`broker_deliveries_dropped_total`.** The broker hands a message to a
subscriber's channel and moves on if that channel is full. It has always done
this; until now it did it silently. A rising `kind="event"` count means a
console permanently missed Session output, and `kind="command"` means an Agent
missed an instruction. Neither surfaces as an error anywhere else.

**`mcp_stdio_wait_duration_seconds`.** This is the platform's one cross-instance
rendezvous: the Control Plane parks an authorized stdio tool call in PostgreSQL,
a Worker claims it, runs a container, and writes the result back where a
different instance reads it. On a multi-instance deployment it is the clearest
single measure of whether that path is healthy.

**`agent_runtime_recoveries_total`.** Sessions adopted after a Worker restart,
labelled by the container state found. Recovery working is good; recovery
happening often is a runtime problem that `agent_session_starts_total` alone
would hide.

**`agent_egress_requests_total{decision="denied"}`.** An Agent trying to reach
something its Manifest does not allow. One is a misconfigured Manifest; a
sustained rate is worth reading the audit log over.

**`metrics_series_dropped_total`.** Always zero. If it is not, instrumentation
is passing an unbounded label and the affected metric is now incomplete.

## Token accounting

`model_gateway_tokens_total` reads the `usage` block an OpenAI-compatible
provider returns. It is incomplete by design in one case: a streamed completion
is forwarded byte for byte without buffering, because holding a response back to
parse a usage block would delay the first token, which is the point of asking
for a stream. Those requests are counted as
`model_gateway_requests_total{result="streamed"}` and their tokens are not
counted at all. Read the two together rather than treating the token counter as
a bill.

A response that carries no `usage` block does not move the counter, rather than
adding a zero that would read as a completion that cost nothing.

## Scraping

Under Compose the endpoints are published on `METRICS_PORT` (9090, Control
Plane) and `WORKER_METRICS_PORT` (9091, Worker).

The Helm chart serves both on `metrics.port` and adds `prometheus.io/scrape`
annotations to each Pod when `metrics.podAnnotations` is set. The Control Plane
Service carries a `metrics` port, and the Worker — which takes no inbound
traffic otherwise — gets a headless Service so a scraper has a stable target.
Setting `metrics.enabled=false` removes the ports, the Service, the annotations,
and passes an empty `METRICS_ADDRESS`, which closes the listener.

Nothing here is authenticated. Reach it over the cluster network or a private
interface; do not route it through the public ingress.
