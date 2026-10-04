package auth

import (
	"crypto/ed25519"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	defaultIssuer      = "kiln"
	defaultAudience    = "kiln"
	jwtLeeway          = 30 * time.Second
	maxTokenBytes      = 8 << 10
	maxJWTCacheEntries = 1024
)

type Claims struct {
	Role         string   `json:"role"`
	ChannelIDs   []string `json:"channels,omitempty"`
	AuthRevision int64    `json:"auth_revision,omitempty"`
	jwt.RegisteredClaims
}

func (c Claims) Username() string {
	return c.Subject
}

func signJWT(priv ed25519.PrivateKey, c Claims) (string, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return "", ErrInvalidSigningKey
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, c)
	tok.Header["typ"] = "JWT"
	return tok.SignedString(priv)
}

func newJWTParser(issuer, audience string) *jwt.Parser {
	if issuer == "" {
		issuer = defaultIssuer
	}
	if audience == "" {
		audience = defaultAudience
	}
	return jwt.NewParser(
		jwt.WithValidMethods([]string{jwt.SigningMethodEdDSA.Alg()}),
		jwt.WithIssuer(issuer),
		jwt.WithAudience(audience),
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
		jwt.WithLeeway(jwtLeeway),
	)
}

func edDSAKeyFunc(pub ed25519.PublicKey) jwt.Keyfunc {
	return func(t *jwt.Token) (any, error) {
		if t.Method != jwt.SigningMethodEdDSA {
			return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
		}
		return pub, nil
	}
}

func parseJWTWithParser(parser *jwt.Parser, keyFunc jwt.Keyfunc, pub ed25519.PublicKey, token string) (Claims, error) {
	if token == "" || len(token) > maxTokenBytes {
		return Claims{}, ErrInvalidToken
	}
	if len(pub) != ed25519.PublicKeySize {
		return Claims{}, ErrInvalidSigningKey
	}
	var claims Claims
	parsed, err := parser.ParseWithClaims(token, &claims, keyFunc)
	if err != nil {
		return Claims{}, mapJWTError(err)
	}
	if !parsed.Valid {
		return Claims{}, ErrInvalidToken
	}
	if claims.Subject == "" || claims.ID == "" || claims.Role == "" {
		return Claims{}, ErrInvalidToken
	}
	if claims.ExpiresAt == nil || claims.IssuedAt == nil {
		return Claims{}, ErrInvalidToken
	}
	return claims, nil
}

func tokenDigest(token string) [32]byte {
	if len(token) <= 1024 {
		var buf [1024]byte
		n := copy(buf[:], token)
		return sha256.Sum256(buf[:n])
	}
	return sha256.Sum256([]byte(token))
}

func validateCachedClaims(claims Claims, now time.Time) error {
	if claims.ExpiresAt == nil || !now.Before(claims.ExpiresAt.Add(jwtLeeway)) {
		return ErrExpiredToken
	}
	if claims.NotBefore != nil && now.Before(claims.NotBefore.Add(-jwtLeeway)) {
		return ErrInvalidToken
	}
	if claims.IssuedAt == nil || now.Before(claims.IssuedAt.Add(-jwtLeeway)) {
		return ErrInvalidToken
	}
	return nil
}

func mapJWTError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, jwt.ErrTokenExpired) {
		return ErrExpiredToken
	}
	if errors.Is(err, jwt.ErrTokenNotValidYet) ||
		errors.Is(err, jwt.ErrTokenUsedBeforeIssued) ||
		errors.Is(err, jwt.ErrTokenInvalidIssuer) ||
		errors.Is(err, jwt.ErrTokenInvalidAudience) ||
		errors.Is(err, jwt.ErrTokenSignatureInvalid) ||
		errors.Is(err, jwt.ErrTokenMalformed) ||
		errors.Is(err, jwt.ErrTokenUnverifiable) ||
		errors.Is(err, jwt.ErrTokenInvalidClaims) {
		return ErrInvalidToken
	}
	return ErrInvalidToken
}
