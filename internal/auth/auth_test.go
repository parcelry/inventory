package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	testJWTSecret     = "test-jwt-secret"
	testServiceSecret = "test-service-secret"
	testLegacyToken   = "test-legacy-token"
)

func newTestVerifier() *Verifier {
	return NewVerifier(testJWTSecret, testServiceSecret, testLegacyToken, "inventory")
}

func sign(t *testing.T, secret string, claims jwt.MapClaims) string {
	t.Helper()
	s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func userToken(t *testing.T, mut func(jwt.MapClaims)) string {
	c := jwt.MapClaims{
		"sub":         "5d0a3f0e-1111-4222-8333-444455556666",
		"email":       "ops@parcelry.example",
		"customer_id": nil,
		"role":        "staff",
		"iss":         "parcelry-core",
		"iat":         time.Now().Unix(),
		"exp":         time.Now().Add(time.Hour).Unix(),
	}
	if mut != nil {
		mut(c)
	}
	return sign(t, testJWTSecret, c)
}

func serviceToken(t *testing.T, mut func(jwt.MapClaims)) string {
	c := jwt.MapClaims{
		"iss":   "core-api",
		"aud":   "inventory",
		"scope": "internal",
		"iat":   time.Now().Unix(),
		"exp":   time.Now().Add(2 * time.Minute).Unix(),
	}
	if mut != nil {
		mut(c)
	}
	return sign(t, testServiceSecret, c)
}

func TestVerifyUser(t *testing.T) {
	v := newTestVerifier()

	p, err := v.VerifyUser(userToken(t, nil))
	if err != nil {
		t.Fatalf("staff token: %v", err)
	}
	if !p.IsStaff() || p.CustomerID != "" || p.Email != "ops@parcelry.example" {
		t.Errorf("unexpected principal %+v", p)
	}

	cust := "0b7f6a52-aaaa-4bbb-8ccc-ddddeeeeffff"
	p, err = v.VerifyUser(userToken(t, func(c jwt.MapClaims) {
		c["role"] = "merchant_admin"
		c["customer_id"] = cust
	}))
	if err != nil {
		t.Fatalf("merchant token: %v", err)
	}
	if p.IsStaff() || p.CustomerID != cust {
		t.Errorf("unexpected principal %+v", p)
	}

	bad := map[string]string{
		"expired":           userToken(t, func(c jwt.MapClaims) { c["exp"] = time.Now().Add(-time.Minute).Unix() }),
		"no exp":            userToken(t, func(c jwt.MapClaims) { delete(c, "exp") }),
		"wrong issuer":      userToken(t, func(c jwt.MapClaims) { c["iss"] = "someone-else" }),
		"unknown role":      userToken(t, func(c jwt.MapClaims) { c["role"] = "root" }),
		"merchant no cust":  userToken(t, func(c jwt.MapClaims) { c["role"] = "merchant_user" }),
		"wrong secret":      sign(t, "other", jwt.MapClaims{"iss": "parcelry-core", "role": "staff", "exp": time.Now().Add(time.Hour).Unix()}),
		"service token":     serviceToken(t, nil),
		"garbage":           "not.a.jwt",
		"alg none":          "eyJhbGciOiJub25lIiwidHlwIjoiSldUIn0.eyJpc3MiOiJwYXJjZWxyeS1jb3JlIiwicm9sZSI6InN0YWZmIn0.",
		"hs512 same secret": signHS512(t),
	}
	for name, tok := range bad {
		if _, err := v.VerifyUser(tok); err == nil {
			t.Errorf("%s: expected rejection", name)
		}
	}
}

func signHS512(t *testing.T) string {
	t.Helper()
	s, err := jwt.NewWithClaims(jwt.SigningMethodHS512, jwt.MapClaims{
		"iss": "parcelry-core", "role": "staff", "exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString([]byte(testJWTSecret))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestVerifyService(t *testing.T) {
	v := newTestVerifier()

	caller, err := v.VerifyService(serviceToken(t, nil))
	if err != nil || caller != "core-api" {
		t.Fatalf("caller=%q err=%v", caller, err)
	}

	bad := map[string]string{
		"wrong audience": serviceToken(t, func(c jwt.MapClaims) { c["aud"] = "shipping" }),
		"no audience":    serviceToken(t, func(c jwt.MapClaims) { delete(c, "aud") }),
		"wrong scope":    serviceToken(t, func(c jwt.MapClaims) { c["scope"] = "public" }),
		"expired":        serviceToken(t, func(c jwt.MapClaims) { c["exp"] = time.Now().Add(-time.Second).Unix() }),
		"no issuer":      serviceToken(t, func(c jwt.MapClaims) { delete(c, "iss") }),
		"user token":     userToken(t, nil),
	}
	for name, tok := range bad {
		if _, err := v.VerifyService(tok); err == nil {
			t.Errorf("%s: expected rejection", name)
		}
	}
}

func TestRequireServiceMiddleware(t *testing.T) {
	v := newTestVerifier()
	var caller string
	h := v.RequireService(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller = CallerFrom(r.Context())
		w.WriteHeader(http.StatusNoContent)
	}))

	do := func(set func(*http.Request)) int {
		req := httptest.NewRequest(http.MethodGet, "/internal/availability", nil)
		set(req)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	if code := do(func(r *http.Request) {}); code != http.StatusUnauthorized {
		t.Errorf("no credentials: got %d", code)
	}
	if code := do(func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+serviceToken(t, nil)) }); code != http.StatusNoContent || caller != "core-api" {
		t.Errorf("service jwt: code=%d caller=%q", code, caller)
	}

	before := LegacyTokenUses()
	if code := do(func(r *http.Request) { r.Header.Set("X-Internal-Token", testLegacyToken) }); code != http.StatusNoContent || caller != "legacy" {
		t.Errorf("legacy token: code=%d caller=%q", code, caller)
	}
	if LegacyTokenUses() != before+1 {
		t.Errorf("legacy counter not incremented")
	}
	if code := do(func(r *http.Request) { r.Header.Set("X-Internal-Token", "wrong") }); code != http.StatusUnauthorized {
		t.Errorf("wrong legacy token: got %d", code)
	}
	// A bad JWT must not fall through to the legacy header.
	if code := do(func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer nope")
		r.Header.Set("X-Internal-Token", testLegacyToken)
	}); code != http.StatusUnauthorized {
		t.Errorf("bad jwt + legacy: got %d", code)
	}
}

func TestLegacyTokenDisabledWhenUnset(t *testing.T) {
	v := NewVerifier(testJWTSecret, testServiceSecret, "", "inventory")
	if v.LegacyTokenOK("") || v.LegacyTokenOK("anything") {
		t.Error("legacy token must be rejected when INTERNAL_API_TOKEN is unset")
	}
}

func TestRequireUserAndStaff(t *testing.T) {
	v := newTestVerifier()
	h := v.RequireUser(RequireStaff(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})))
	do := func(tok string) int {
		req := httptest.NewRequest(http.MethodPost, "/v1/receipts", nil)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if c := do(""); c != http.StatusUnauthorized {
		t.Errorf("no token: %d", c)
	}
	if c := do(userToken(t, nil)); c != http.StatusOK {
		t.Errorf("staff: %d", c)
	}
	merchant := userToken(t, func(c jwt.MapClaims) {
		c["role"] = "merchant_admin"
		c["customer_id"] = "0b7f6a52-aaaa-4bbb-8ccc-ddddeeeeffff"
	})
	if c := do(merchant); c != http.StatusForbidden {
		t.Errorf("merchant: %d", c)
	}
}
