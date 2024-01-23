// Package auth verifies user JWTs issued by core-api and the internal API
// token on /internal.
package auth

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"

	"github.com/golang-jwt/jwt/v5"
)

const (
	userIssuer = "parcelry-core"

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

// Verifier checks tokens against the configured secrets.
type Verifier struct {
	jwtSecret   []byte
	legacyToken string
}

func NewVerifier(jwtSecret, legacyToken string) *Verifier {
	return &Verifier{jwtSecret: []byte(jwtSecret), legacyToken: legacyToken}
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

// LegacyTokenOK reports whether tok matches INTERNAL_API_TOKEN.
func (v *Verifier) LegacyTokenOK(tok string) bool {
	if v.legacyToken == "" || tok == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(tok), []byte(v.legacyToken)) == 1
}

type ctxKey int

const principalKey ctxKey = iota

func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey, p)
}

// PrincipalFrom returns the user set by RequireUser.
func PrincipalFrom(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey).(Principal)
	return p, ok
}
