// Command inventory is the Parcelry inventory service.
//
//	inventory serve     HTTP API
//	inventory worker    event consumer
//	inventory migrate   apply database migrations
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/parcelry/inventory/internal/api"
	"github.com/parcelry/inventory/internal/auth"
	"github.com/parcelry/inventory/internal/config"
	"github.com/parcelry/inventory/internal/events"
	"github.com/parcelry/inventory/internal/migrate"
	"github.com/parcelry/inventory/internal/store"
	"github.com/parcelry/inventory/internal/worker"
	"github.com/parcelry/inventory/migrations"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: inventory serve|worker|migrate")
		os.Exit(2)
	}
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		os.Exit(2)
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel})))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	switch os.Args[1] {
	case "serve":
		err = serve(ctx, cfg)
	case "worker":
		err = runWorker(ctx, cfg)
	case "migrate":
		err = runMigrate(ctx, cfg)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n", os.Args[1])
		os.Exit(2)
	}
	if err != nil {
		slog.Error("exiting", "err", err)
		os.Exit(1)
	}
}

func runMigrate(ctx context.Context, cfg config.Config) error {
	conn, err := pgx.Connect(ctx, cfg.PGDSN)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer conn.Close(context.Background())
	return migrate.Run(ctx, conn, migrations.FS)
}

func serve(ctx context.Context, cfg config.Config) error {
	if err := config.Require("PG_DSN", "JWT_SECRET"); err != nil {
		return err
	}
	st, err := store.Open(ctx, cfg.PGDSN)
	if err != nil {
		return err
	}
	defer st.Close()

	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           api.NewServer(st, auth.NewVerifier(cfg.JWTSecret, cfg.InternalAPIToken), cfg.MultiWarehouseSplit).Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	errc := make(chan error, 1)
	go func() {
		slog.Info("http server listening", "addr", cfg.HTTPAddr)
		errc <- srv.ListenAndServe()
	}()

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}

func runWorker(ctx context.Context, cfg config.Config) error {
	if err := config.Require("PG_DSN", "AMQP_URL"); err != nil {
		return err
	}
	st, err := store.Open(ctx, cfg.PGDSN)
	if err != nil {
		return err
	}
	defer st.Close()

	slog.Info("worker started")
	return events.NewConsumer(cfg.AMQPURL, worker.NewHandler(st).Handle).Run(ctx)
}
