// Command inventory is the Parcelry inventory service.
//
//	inventory serve     HTTP API
//	inventory worker    event consumer and background jobs
//	inventory migrate   apply database migrations
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/parcelry/inventory/internal/api"
	"github.com/parcelry/inventory/internal/auth"
	"github.com/parcelry/inventory/internal/config"
	"github.com/parcelry/inventory/internal/events"
	"github.com/parcelry/inventory/internal/jobs"
	"github.com/parcelry/inventory/internal/migrate"
	"github.com/parcelry/inventory/internal/store"
	"github.com/parcelry/inventory/internal/worker"
	"github.com/parcelry/inventory/migrations"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const usage = `usage: inventory <command>

commands:
  serve     run the HTTP API
  worker    run the event consumer and background jobs
  migrate   apply pending database migrations
  version   print the version`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	cmd := os.Args[1]
	if cmd == "version" || cmd == "--version" {
		fmt.Println(version)
		return
	}
	if cmd == "help" || cmd == "-h" || cmd == "--help" {
		fmt.Println(usage)
		return
	}

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		os.Exit(2)
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel})).
		With("service", config.ServiceName, "cmd", cmd))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	switch cmd {
	case "serve":
		err = serve(ctx, cfg)
	case "worker":
		err = runWorker(ctx, cfg)
	case "migrate":
		err = runMigrate(ctx, cfg)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s\n", cmd, usage)
		os.Exit(2)
	}
	if err != nil {
		slog.Error("exiting", "err", err)
		os.Exit(1)
	}
}

func runMigrate(ctx context.Context, cfg config.Config) error {
	if err := config.Require("PG_DSN"); err != nil {
		return err
	}
	conn, err := pgx.Connect(ctx, cfg.PGDSN)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer conn.Close(context.Background())
	return migrate.Run(ctx, conn, migrations.FS)
}

func serve(ctx context.Context, cfg config.Config) error {
	if err := config.Require("PG_DSN", "JWT_SECRET", "SERVICE_AUTH_SECRET"); err != nil {
		return err
	}
	if cfg.InternalAPIToken == "" {
		slog.Info("INTERNAL_API_TOKEN not set; X-Internal-Token is disabled")
	}
	st, err := store.Open(ctx, cfg.PGDSN, cfg.ReservationTTL)
	if err != nil {
		return err
	}
	defer st.Close()

	verifier := auth.NewVerifier(cfg.JWTSecret, cfg.ServiceAuthSecret, cfg.InternalAPIToken, config.ServiceName)
	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           api.NewServer(st, verifier).Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       90 * time.Second,
	}

	errc := make(chan error, 1)
	go func() {
		slog.Info("http server listening", "addr", cfg.HTTPAddr, "version", version,
			"reservation_ttl", cfg.ReservationTTL.String())
		errc <- srv.ListenAndServe()
	}()

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	slog.Info("shutting down http server")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	if n := auth.LegacyTokenUses(); n > 0 {
		slog.Info("legacy X-Internal-Token requests served", "count", n)
	}
	return nil
}

func runWorker(ctx context.Context, cfg config.Config) error {
	if err := config.Require("PG_DSN", "AMQP_URL"); err != nil {
		return err
	}
	st, err := store.Open(ctx, cfg.PGDSN, cfg.ReservationTTL)
	if err != nil {
		return err
	}
	defer st.Close()

	pub := events.NewPublisher(cfg.AMQPURL)
	defer pub.Close()
	consumer := events.NewConsumer(cfg.AMQPURL, worker.NewHandler(st).Handle)

	background := []jobs.Job{
		jobs.OutboxPublisher(st, pub, time.Second),
		jobs.ReservationSweeper(st, cfg.SweepInterval),
		jobs.LowStockScan(st, cfg.LowStockInterval),
		jobs.Cleanup(st),
	}

	var wg sync.WaitGroup
	for _, j := range background {
		wg.Add(1)
		go func() {
			defer wg.Done()
			j.Loop(ctx)
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		consumer.Run(ctx) //nolint:errcheck
	}()

	health := workerHealth(cfg.WorkerHealthAddr, st, pub, consumer)
	go func() {
		if err := health.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Warn("worker health listener stopped", "err", err)
		}
	}()

	slog.Info("worker started", "version", version,
		"sweep_interval", cfg.SweepInterval.String(), "low_stock_interval", cfg.LowStockInterval.String())
	<-ctx.Done()
	slog.Info("shutting down worker")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	health.Shutdown(shutdownCtx) //nolint:errcheck

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(25 * time.Second):
		return errors.New("worker did not stop in time")
	}
	return nil
}

// workerHealth serves /healthz and /readyz for the worker's probes.
func workerHealth(addr string, st *store.Store, pub *events.Publisher, c *events.Consumer) *http.Server {
	write := func(w http.ResponseWriter, status int, body map[string]any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(body) //nolint:errcheck
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		write(w, http.StatusOK, map[string]any{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		var reason string
		switch {
		case st.Ping(r.Context()) != nil:
			reason = "database unreachable"
		case !c.Connected() || pub.Ping() != nil:
			reason = "broker unreachable"
		}
		if reason != "" {
			write(w, http.StatusServiceUnavailable, map[string]any{
				"error": map[string]string{"code": "not_ready", "message": reason},
			})
			return
		}
		write(w, http.StatusOK, map[string]any{"status": "ok"})
	})
	return &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
}
