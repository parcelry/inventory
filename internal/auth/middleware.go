package auth

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
)

// legacyTokenUses counts /internal requests authenticated with the static
// X-Internal-Token header since process start.
var legacyTokenUses atomic.Int64

// LegacyTokenUses returns the number of requests that used X-Internal-Token.
func LegacyTokenUses() int64 { return legacyTokenUses.Load() }

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

func deny(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
		"error": map[string]string{"code": code, "message": msg},
	})
}

// RequireUser authenticates /v1 requests with a core-api user JWT.
func (v *Verifier) RequireUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := bearer(r)
		if tok == "" {
			deny(w, http.StatusUnauthorized, "unauthorized", "missing bearer token")
			return
		}
		p, err := v.VerifyUser(tok)
		if err != nil {
			slog.Debug("user token rejected", "err", err)
			deny(w, http.StatusUnauthorized, "unauthorized", "invalid or expired token")
			return
		}
		next.ServeHTTP(w, r.WithContext(WithPrincipal(r.Context(), p)))
	})
}

// RequireStaff rejects non-staff principals. Use after RequireUser.
func RequireStaff(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := PrincipalFrom(r.Context())
		if !ok || !p.IsStaff() {
			deny(w, http.StatusForbidden, "forbidden", "staff only")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RequireService authenticates /internal requests. A service JWT is
// preferred; callers still on parcelry-common v1 send X-Internal-Token.
func (v *Verifier) RequireService(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if tok := bearer(r); tok != "" {
			caller, err := v.VerifyService(tok)
			if err != nil {
				slog.Debug("service token rejected", "err", err)
				deny(w, http.StatusUnauthorized, "unauthorized", "invalid service token")
				return
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), callerKey, caller)))
			return
		}

		if legacy := r.Header.Get("X-Internal-Token"); legacy != "" {
			if !v.LegacyTokenOK(legacy) {
				deny(w, http.StatusUnauthorized, "unauthorized", "invalid internal token")
				return
			}
			n := legacyTokenUses.Add(1)
			slog.Warn("legacy X-Internal-Token used",
				"path", r.URL.Path, "user_agent", r.UserAgent(), "count", n)
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), callerKey, "legacy")))
			return
		}

		deny(w, http.StatusUnauthorized, "unauthorized", "missing service token")
	})
}
