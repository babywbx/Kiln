package auth

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/babywbx/kiln/modules/apperr"
	"github.com/babywbx/kiln/modules/config"
	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"
)

var (
	ErrInvalidCredentials = apperr.New(apperr.CodeUnauthorized, 401, "invalid username or password")
	ErrInvalidToken       = apperr.New(apperr.CodeUnauthorized, 401, "invalid token")
	ErrExpiredToken       = apperr.New(apperr.CodeUnauthorized, 401, "token expired")
	ErrForbiddenChannel   = apperr.New(apperr.CodeForbidden, 403, "channel not allowed")
	ErrCurrentPassword    = apperr.New(apperr.Code("current_password_invalid"), 422, "current password is incorrect")
	ErrUsernameTaken      = apperr.New(apperr.Code("username_taken"), 409, "username is already in use")
)

type Service struct {
	priv          ed25519.PrivateKey
	pub           ed25519.PublicKey
	ttl           time.Duration
	issuer        string
	audience      string
	bcryptCost    int
	bcryptSem     chan struct{}
	parser        *jwt.Parser
	keyFunc       jwt.Keyfunc
	users         map[string]config.User
	mu            sync.RWMutex
	cacheMu       sync.RWMutex
	tokenCache    map[[32]byte]Claims
	tokenRing     [maxJWTCacheEntries][32]byte
	tokenRingUsed [maxJWTCacheEntries]bool
	tokenRingNext int
}

type LoginResult struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
	Username  string    `json:"username"`
	Role      string    `json:"role"`
}

type Options struct {
	DataDir string
	Keys    *KeyMaterial
}

func New(cfg config.Auth, ttl time.Duration, opts Options) (*Service, error) {
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	var km KeyMaterial
	var err error
	if opts.Keys != nil {
		km = *opts.Keys
	} else {
		km, err = ResolveKeys(
			cfg.TokenPrivateKey,
			cfg.TokenPublicKey,
			cfg.TokenPrivateKeyFile,
			cfg.TokenPublicKeyFile,
			opts.DataDir,
		)
		if err != nil {
			return nil, err
		}
	}
	if len(km.Private) != ed25519.PrivateKeySize || len(km.Public) != ed25519.PublicKeySize {
		return nil, ErrInvalidSigningKey
	}
	issuer := strings.TrimSpace(cfg.TokenIssuer)
	if issuer == "" {
		issuer = defaultIssuer
	}
	audience := strings.TrimSpace(cfg.TokenAudience)
	if audience == "" {
		audience = defaultAudience
	}
	m := make(map[string]config.User, len(cfg.Users))
	for _, u := range cfg.Users {
		if u.ConfigName == "" {
			u.ConfigName = u.Username
		}
		if u.Revision <= 0 {
			u.Revision = 1
		}
		m[u.Username] = u
	}
	return &Service{
		priv:       km.Private,
		pub:        km.Public,
		ttl:        ttl,
		issuer:     issuer,
		audience:   audience,
		bcryptCost: bcrypt.DefaultCost,
		bcryptSem:  make(chan struct{}, max(min(runtime.GOMAXPROCS(0)/2, 4), 1)),
		parser:     newJWTParser(issuer, audience),
		keyFunc:    edDSAKeyFunc(km.Public),
		users:      m,
		tokenCache: make(map[[32]byte]Claims),
	}, nil
}

func NewForTest(users []config.User, ttl time.Duration) (*Service, error) {
	km, err := GenerateEd25519()
	if err != nil {
		return nil, err
	}
	return NewForTestWithOptions(config.Auth{
		TokenIssuer:   defaultIssuer,
		TokenAudience: defaultAudience,
		Users:         users,
	}, ttl, Options{Keys: &km})
}

func NewForTestWithOptions(cfg config.Auth, ttl time.Duration, opts Options) (*Service, error) {
	svc, err := New(cfg, ttl, opts)
	if err != nil {
		return nil, err
	}
	svc.bcryptCost = bcrypt.MinCost
	return svc, nil
}

func (s *Service) Login(username, password string) (LoginResult, error) {
	s.mu.RLock()
	u, ok := s.users[username]
	s.mu.RUnlock()
	if !ok {
		return LoginResult{}, ErrInvalidCredentials
	}
	if err := s.verifyPasswordBounded(u.PasswordHash, password); err != nil {
		return LoginResult{}, ErrInvalidCredentials
	}
	now := time.Now().UTC()
	exp := now.Add(s.ttl)
	jti, err := randomJTI()
	if err != nil {
		return LoginResult{}, apperr.Internal(err)
	}
	claims := Claims{
		Role:         u.Role,
		ChannelIDs:   append([]string(nil), u.ChannelIDs...),
		AuthRevision: u.Revision,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    s.issuer,
			Subject:   u.Username,
			Audience:  jwt.ClaimStrings{s.audience},
			ExpiresAt: jwt.NewNumericDate(exp),
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ID:        jti,
		},
	}
	token, err := signJWT(s.priv, claims)
	if err != nil {
		return LoginResult{}, apperr.Internal(err)
	}
	return LoginResult{
		Token:     token,
		ExpiresAt: exp,
		Username:  u.Username,
		Role:      u.Role,
	}, nil
}

func (s *Service) IssuePreview(channelID string, ttl time.Duration) (string, time.Time, error) {
	channelID = strings.TrimSpace(channelID)
	if channelID == "" {
		return "", time.Time{}, apperr.New(apperr.CodeInvalid, 400, "channel id required")
	}
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	now := time.Now().UTC()
	expiresAt := now.Add(ttl)
	jti, err := randomJTI()
	if err != nil {
		return "", time.Time{}, apperr.Internal(err)
	}
	claims := Claims{
		Role:       "preview",
		ChannelIDs: []string{channelID},
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    s.issuer,
			Subject:   "admin-preview",
			Audience:  jwt.ClaimStrings{s.audience},
			ExpiresAt: jwt.NewNumericDate(expiresAt),
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ID:        jti,
		},
	}
	token, err := signJWT(s.priv, claims)
	if err != nil {
		return "", time.Time{}, apperr.Internal(err)
	}
	return token, expiresAt, nil
}

func (s *Service) Parse(token string) (Claims, error) {
	token = strings.TrimSpace(token)
	if token == "" || len(token) > maxTokenBytes {
		return Claims{}, ErrInvalidToken
	}
	digest := tokenDigest(token)
	var claims Claims
	s.cacheMu.RLock()
	cached, hit := s.tokenCache[digest]
	s.cacheMu.RUnlock()
	if hit {
		if err := validateCachedClaims(cached, time.Now()); err != nil {
			if errors.Is(err, ErrExpiredToken) {
				s.cacheMu.Lock()
				delete(s.tokenCache, digest)
				s.cacheMu.Unlock()
			}
			return Claims{}, err
		}
		claims = cached
	} else {
		var err error
		claims, err = parseJWTWithParser(s.parser, s.keyFunc, s.pub, token)
		if err != nil {
			return Claims{}, err
		}
		s.cacheMu.Lock()
		if _, exists := s.tokenCache[digest]; !exists {
			if s.tokenRingUsed[s.tokenRingNext] {
				victim := s.tokenRing[s.tokenRingNext]
				if victim != digest {
					delete(s.tokenCache, victim)
				}
			}
			s.tokenRing[s.tokenRingNext] = digest
			s.tokenRingUsed[s.tokenRingNext] = true
			s.tokenRingNext = (s.tokenRingNext + 1) % maxJWTCacheEntries
		}
		s.tokenCache[digest] = claims
		s.cacheMu.Unlock()
	}
	if claims.Role == "preview" {
		return claims, nil
	}
	s.mu.RLock()
	user, ok := s.users[claims.Username()]
	s.mu.RUnlock()
	if !ok || (claims.AuthRevision == 0 && user.Revision > 1) || (claims.AuthRevision > 0 && claims.AuthRevision != user.Revision) {
		return Claims{}, ErrInvalidToken
	}
	return claims, nil
}

func (s *Service) ChangeCredentials(
	username, currentPassword, newUsername, newPassword string,
	persist func(string, config.User, int64) error,
) (LoginResult, error) {
	newUsername = strings.TrimSpace(newUsername)
	if newUsername == "" {
		newUsername = username
	}
	if !utf8.ValidString(newUsername) || utf8.RuneCountInString(newUsername) > 64 || strings.IndexFunc(newUsername, unicode.IsControl) >= 0 {
		return LoginResult{}, apperr.New(apperr.CodeInvalid, 400, "username invalid")
	}
	if len(newPassword) > 72 || (newPassword != "" && len(newPassword) < 8) {
		return LoginResult{}, apperr.New(apperr.CodeInvalid, 400, "new password must be between 8 and 72 bytes")
	}
	if newUsername == username && newPassword == "" {
		return LoginResult{}, apperr.New(apperr.CodeInvalid, 400, "no account changes requested")
	}

	s.mu.RLock()
	user, ok := s.users[username]
	s.mu.RUnlock()
	if !ok || s.verifyPasswordBounded(user.PasswordHash, currentPassword) != nil {
		return LoginResult{}, ErrCurrentPassword
	}
	updated := user
	updated.Username = newUsername
	if newPassword != "" {
		hash, err := s.hashPasswordBounded(newPassword)
		if err != nil {
			return LoginResult{}, apperr.Internal(err)
		}
		updated.PasswordHash = hash
	}

	s.mu.Lock()
	current, stillExists := s.users[username]
	if !stillExists || current.Revision != user.Revision || current.PasswordHash != user.PasswordHash {
		s.mu.Unlock()
		return LoginResult{}, apperr.New(apperr.CodeConflict, 409, "account was updated elsewhere")
	}
	if existing, exists := s.users[newUsername]; exists && existing.Username != username {
		s.mu.Unlock()
		return LoginResult{}, ErrUsernameTaken
	}
	if persist != nil {
		if err := persist(username, updated, user.Revision); err != nil {
			s.mu.Unlock()
			return LoginResult{}, err
		}
	}
	updated.Revision = user.Revision + 1
	delete(s.users, username)
	s.users[newUsername] = updated
	s.mu.Unlock()

	s.cacheMu.Lock()
	clear(s.tokenCache)
	clear(s.tokenRingUsed[:])
	s.tokenRingNext = 0
	s.cacheMu.Unlock()

	password := currentPassword
	if newPassword != "" {
		password = newPassword
	}
	return s.Login(newUsername, password)
}

func (s *Service) CanAccessChannel(c Claims, channelID string) bool {
	if c.Role == "admin" || len(c.ChannelIDs) == 0 {
		return true
	}
	return slices.Contains(c.ChannelIDs, channelID)
}

func randomJTI() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

func BearerToken(h string) string {
	h = strings.TrimSpace(h)
	if len(h) >= 7 && strings.EqualFold(h[:7], "Bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

func (s *Service) verifyPasswordBounded(hash, plain string) error {
	if s.bcryptSem != nil {
		s.bcryptSem <- struct{}{}
		defer func() { <-s.bcryptSem }()
	}
	return VerifyPassword(hash, plain)
}

func (s *Service) hashPasswordBounded(plain string) (string, error) {
	if s.bcryptSem != nil {
		s.bcryptSem <- struct{}{}
		defer func() { <-s.bcryptSem }()
	}
	return hashPasswordWithCost(plain, s.bcryptCost)
}

func FormatUserError(err error) string {
	if errors.Is(err, ErrInvalidCredentials) {
		return "invalid username or password"
	}
	if errors.Is(err, ErrExpiredToken) {
		return "token expired"
	}
	if errors.Is(err, ErrInvalidToken) {
		return "invalid token"
	}
	if errors.Is(err, ErrForbiddenChannel) {
		return "channel not allowed"
	}
	return "auth error"
}
