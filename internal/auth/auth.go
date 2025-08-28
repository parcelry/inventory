// Package auth verifies user JWTs issued by core-api and service-to-service
// tokens on /internal.
package auth

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"

	"github.com/golang-jwt/jwt/v5"
)

const (
	userIssuer    = "parcelry-core"
	internalScope = "internal"

	RoleStaff         = "staff"
	RoleMerchantAdmin = "merchant_admin"
	RoleMerchantUser  = "merchant_user"
)

var ErrInvalidToken = errors.New("invalid token")

// Principal is the authenticated user of a /v1 request.
type Principal struct {
	UserID     string
	Email      string
	CustomerID string // empty for staff
	Role       string
}

func (p Principal) IsStaff() bool { return p.Role == RoleStaff }

type userClaims struct {
	Email      string  `json:"email"`
	CustomerID *string `json:"customer_id"`
	Role       string  `json:"role"`
	jwt.RegisteredClaims
}

type serviceClaims struct {
	Scope string `json:"scope"`
	jwt.RegisteredClaims
}

// Verifier checks tokens against the configured secrets.
type Verifier struct {
	jwtSecret     []byte
	serviceSecret []byte
	legacyToken   string
	audience      string
}

func NewVerifier(jwtSecret, serviceSecret, legacyToken, audience string) *Verifier {
	return &Verifier{
		jwtSecret:     []byte(jwtSecret),
		serviceSecret: []byte(serviceSecret),
		legacyToken:   legacyToken,
		audience:      audience,
	}
}

// VerifyUser validates a core-api user token and returns its principal.
func (v *Verifier) VerifyUser(token string) (Principal, error) {
	var claims userClaims
	_, err := jwt.ParseWithClaims(token, &claims,
		func(*jwt.Token) (any, error) { return v.jwtSecret, nil },
		jwt.WithValidMethods([]string{"HS256"}),
		jwt.WithIssuer(userIssuer),
		jwt.WithExpirationRequired(),
	)
	if err != nil {
		return Principal{}, fmt.Errorf("%w: %v", ErrInvalidToken, err)
	}
	switch claims.Role {
	case RoleStaff, RoleMerchantAdmin, RoleMerchantUser:
	default:
		return Principal{}, fmt.Errorf("%w: unknown role %q", ErrInvalidToken, claims.Role)
	}
	p := Principal{UserID: claims.Subject, Email: claims.Email, Role: claims.Role}
	if claims.CustomerID != nil {
		p.CustomerID = *claims.CustomerID
	}
	if !p.IsStaff() && p.CustomerID == "" {
		return Principal{}, fmt.Errorf("%w: merchant token without customer_id", ErrInvalidToken)
	}
	return p, nil
}

// VerifyService validates a service token and returns the calling service.
func (v *Verifier) VerifyService(token string) (string, error) {
	var claims serviceClaims
	_, err := jwt.ParseWithClaims(token, &claims,
		func(*jwt.Token) (any, error) { return v.serviceSecret, nil },
		jwt.WithValidMethods([]string{"HS256"}),
		jwt.WithAudience(v.audience),
		jwt.WithExpirationRequired(),
	)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidToken, err)
	}
	if claims.Scope != internalScope {
		return "", fmt.Errorf("%w: scope %q", ErrInvalidToken, claims.Scope)
	}
	if claims.Issuer == "" {
		return "", fmt.Errorf("%w: missing iss", ErrInvalidToken)
	}
	return claims.Issuer, nil
}

// LegacyTokenOK reports whether tok matches INTERNAL_API_TOKEN.
func (v *Verifier) LegacyTokenOK(tok string) bool {
	if v.legacyToken == "" || tok == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(tok), []byte(v.legacyToken)) == 1
}

type ctxKey int

const (
	principalKey ctxKey = iota
	callerKey
)

func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey, p)
}

// PrincipalFrom returns the user set by RequireUser.
func PrincipalFrom(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey).(Principal)
	return p, ok
}

// CallerFrom returns the calling service set by RequireService.
func CallerFrom(ctx context.Context) string {
	s, _ := ctx.Value(callerKey).(string)
	return s
}
