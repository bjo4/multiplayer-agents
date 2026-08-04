package metrics

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"
)

// Serve exposes a registry on its own listener, which carries nothing but
// /metrics. Both binaries use it so an operator can scrape the Worker the same
// way as the Control Plane, and so neither exposes operational internals on a
// port a tenant can reach. An empty address disables the endpoint.
//
// The returned server is nil when the endpoint is disabled; Shutdown tolerates
// that, so callers do not need to test for it.
func Serve(address string, registry *Registry, log *slog.Logger) *http.Server {
	if address == "" {
		log.Info("metrics endpoint disabled")
		return nil
	}
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", registry.Handler())
	server := &http.Server{
		Addr: address, Handler: mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		log.Info("metrics listening", "address", address)
		// A failed metrics listener must not take the process down: losing
		// observability is worse than a restart loop only if the workload dies
		// with it.
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("serve metrics", "error", err)
		}
	}()
	return server
}

// Shutdown stops a server returned by Serve, if there is one.
func Shutdown(ctx context.Context, server *http.Server) {
	if server == nil {
		return
	}
	_ = server.Shutdown(ctx)
}
