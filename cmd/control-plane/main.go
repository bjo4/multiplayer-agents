package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/bjo4/multiplayer-agents/internal/broker"
	"github.com/bjo4/multiplayer-agents/internal/config"
	"github.com/bjo4/multiplayer-agents/internal/httpapi"
	"github.com/bjo4/multiplayer-agents/internal/metrics"
	"github.com/bjo4/multiplayer-agents/internal/migrate"
	"github.com/bjo4/multiplayer-agents/internal/objectstore"
	"github.com/bjo4/multiplayer-agents/internal/store"
	"github.com/bjo4/multiplayer-agents/internal/tracing"
)

func main() {
	// Wrapped so any line logged with a request context carries its trace id.
	logger := slog.New(tracing.WrapLogHandler(slog.NewJSONHandler(os.Stdout, nil)))
	cfg, err := config.Load()
	if err != nil {
		logger.Error("load configuration", "error", err)
		os.Exit(1)
	}
	ctx := context.Background()
	var st store.Store
	if cfg.DatabaseURL == "" {
		logger.Warn("DATABASE_URL is unset; using non-persistent in-memory storage")
		st = store.NewMemory()
	} else {
		if err := migrate.Run(ctx, cfg.DatabaseURL); err != nil {
			logger.Error("apply database migrations", "error", err)
			os.Exit(1)
		}
		postgres, err := store.NewPostgres(ctx, cfg.DatabaseURL)
		if err != nil {
			logger.Error("initialize postgres", "error", err)
			os.Exit(1)
		}
		st = postgres
	}
	defer st.Close()

	// One registry for the whole process: the broker is built before the API but
	// must appear in the same scrape.
	registry := metrics.NewRegistry()
	metrics.AddGoRuntimeCollector(registry)
	brokerMetrics := broker.NewMetrics(registry)
	tracer := tracing.New(tracing.Config{
		Endpoint:    cfg.Tracing.Endpoint,
		ServiceName: cfg.Tracing.ServiceName,
		SampleRatio: cfg.Tracing.SampleRatio,
	}, logger)

	var eventBroker broker.Broker
	if cfg.NATSURL == "" {
		logger.Warn("NATS_URL is unset; using in-process event broker")
		memoryBroker := broker.NewMemory()
		memoryBroker.SetMetrics(brokerMetrics)
		eventBroker = memoryBroker
	} else {
		natsBroker, err := broker.NewNATS(cfg.NATSURL)
		if err != nil {
			logger.Error("initialize nats", "error", err)
			os.Exit(1)
		}
		natsBroker.SetMetrics(brokerMetrics)
		natsBroker.SetTracer(tracer)
		eventBroker = natsBroker
	}
	defer eventBroker.Close()

	var objects objectstore.Store
	if cfg.ObjectEndpoint == "" {
		local, err := objectstore.NewLocal(cfg.ObjectLocalDir)
		if err != nil {
			logger.Error("initialize local object store", "error", err)
			os.Exit(1)
		}
		objects = local
		logger.Warn("OBJECT_STORE_ENDPOINT is unset; using local object storage", "directory", cfg.ObjectLocalDir)
	} else {
		minioStore, err := objectstore.NewMinIO(ctx, cfg.ObjectEndpoint, cfg.ObjectAccessKey, cfg.ObjectSecretKey, cfg.ObjectBucket, cfg.ObjectSecure)
		if err != nil {
			logger.Error("initialize object store", "error", err)
			os.Exit(1)
		}
		objects = minioStore
	}

	api, err := httpapi.New(st, eventBroker, objects, cfg, logger, registry, tracer)
	if err != nil {
		logger.Error("initialize API", "error", err)
		os.Exit(1)
	}
	metricsServer := metrics.Serve(cfg.MetricsAddress, registry, logger)
	server := &http.Server{
		Addr: cfg.Address, Handler: api.Handler(),
		ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 75 * time.Second,
	}
	go func() {
		logger.Info("control plane listening", "address", cfg.Address)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("serve", "error", err)
			os.Exit(1)
		}
	}()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	<-signals
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = server.Shutdown(shutdownCtx)
	metrics.Shutdown(shutdownCtx, metricsServer)
	// Flushed after the listener stops, so the spans describing the requests
	// that were in flight at shutdown are the ones that make it out.
	tracer.Shutdown(shutdownCtx)
}
