package config

import (
	"log/slog"
	"testing"
	"time"
)

func TestLoadDefaults(t *testing.T) {
	for _, k := range []string{"HTTP_ADDR", "RESERVATION_TTL_MINUTES", "LOG_LEVEL", "SWEEP_INTERVAL_SECONDS"} {
		t.Setenv(k, "")
	}
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.HTTPAddr != ":8080" {
		t.Errorf("HTTPAddr = %q", c.HTTPAddr)
	}
	if c.ReservationTTL != 60*time.Minute {
		t.Errorf("ReservationTTL = %v", c.ReservationTTL)
	}
	if c.SweepInterval != time.Minute {
		t.Errorf("SweepInterval = %v", c.SweepInterval)
	}
	if c.LogLevel != slog.LevelInfo {
		t.Errorf("LogLevel = %v", c.LogLevel)
	}
}

func TestLoadOverrides(t *testing.T) {
	t.Setenv("HTTP_ADDR", ":9999")
	t.Setenv("RESERVATION_TTL_MINUTES", "15")
	t.Setenv("LOG_LEVEL", "DEBUG")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.HTTPAddr != ":9999" || c.ReservationTTL != 15*time.Minute || c.LogLevel != slog.LevelDebug {
		t.Errorf("unexpected config: %+v", c)
	}
}

func TestLoadRejectsBadValues(t *testing.T) {
	t.Setenv("RESERVATION_TTL_MINUTES", "soon")
	if _, err := Load(); err == nil {
		t.Error("expected error for non-numeric TTL")
	}
	t.Setenv("RESERVATION_TTL_MINUTES", "0")
	if _, err := Load(); err == nil {
		t.Error("expected error for zero TTL")
	}
	t.Setenv("RESERVATION_TTL_MINUTES", "")
	t.Setenv("LOG_LEVEL", "loud")
	if _, err := Load(); err == nil {
		t.Error("expected error for unknown log level")
	}
}

func TestRequire(t *testing.T) {
	t.Setenv("PG_DSN", "postgres://x")
	t.Setenv("AMQP_URL", "")
	if err := Require("PG_DSN"); err != nil {
		t.Errorf("unexpected: %v", err)
	}
	if err := Require("PG_DSN", "AMQP_URL"); err == nil {
		t.Error("expected error for missing AMQP_URL")
	}
}
