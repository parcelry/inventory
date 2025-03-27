// Package config reads service configuration from the environment.
package config

import (
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"
)

// ServiceName is the name this service uses as JWT audience and event source.
const ServiceName = "inventory"

type Config struct {
	PGDSN             string
	AMQPURL           string
	JWTSecret         string
	ServiceAuthSecret string
	InternalAPIToken  string
	HTTPAddr          string
	WorkerHealthAddr  string
	ReservationTTL    time.Duration
	SweepInterval     time.Duration
	LowStockInterval  time.Duration
	LogLevel          slog.Level

	// MultiWarehouseSplit allowed an order to be reserved across warehouses.
	MultiWarehouseSplit bool
}

// Load reads the environment. It does not validate; call Require for the
// settings a subcommand needs.
func Load() (Config, error) {
	c := Config{
		PGDSN:             os.Getenv("PG_DSN"),
		AMQPURL:           os.Getenv("AMQP_URL"),
		JWTSecret:         os.Getenv("JWT_SECRET"),
		ServiceAuthSecret: os.Getenv("SERVICE_AUTH_SECRET"),
		InternalAPIToken:  os.Getenv("INTERNAL_API_TOKEN"),
		HTTPAddr:          envOr("HTTP_ADDR", ":8080"),
		WorkerHealthAddr:  envOr("WORKER_HEALTH_ADDR", ":8081"),
	}

	ttl, err := envInt("RESERVATION_TTL_MINUTES", 60)
	if err != nil {
		return c, err
	}
	if ttl <= 0 {
		return c, fmt.Errorf("RESERVATION_TTL_MINUTES must be positive, got %d", ttl)
	}
	c.ReservationTTL = time.Duration(ttl) * time.Minute

	sweep, err := envInt("SWEEP_INTERVAL_SECONDS", 60)
	if err != nil {
		return c, err
	}
	c.SweepInterval = time.Duration(sweep) * time.Second

	low, err := envInt("LOW_STOCK_SCAN_SECONDS", 300)
	if err != nil {
		return c, err
	}
	c.LowStockInterval = time.Duration(low) * time.Second

	if v := os.Getenv("ENABLE_MULTI_WAREHOUSE_SPLIT"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return c, fmt.Errorf("ENABLE_MULTI_WAREHOUSE_SPLIT: %w", err)
		}
		c.MultiWarehouseSplit = b
	}

	c.LogLevel, err = parseLevel(os.Getenv("LOG_LEVEL"))
	if err != nil {
		return c, err
	}
	return c, nil
}

// Require returns an error naming the first of the given variables that is unset.
func Require(names ...string) error {
	for _, n := range names {
		if os.Getenv(n) == "" {
			return fmt.Errorf("%s is required", n)
		}
	}
	return nil
}

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func envInt(name string, def int) (int, error) {
	v := os.Getenv(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	return n, nil
}

func parseLevel(s string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "info":
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	}
	return slog.LevelInfo, fmt.Errorf("LOG_LEVEL: unknown level %q", s)
}
