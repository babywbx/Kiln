package admintoken

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/babywbx/kiln/modules/store"
)

type Scope string

const (
	ScopeRead    Scope = "read"
	ScopeWrite   Scope = "write"
	ScopeDelete  Scope = "delete"
	ScopeRefresh Scope = "refresh"
)

var AllScopes = []Scope{ScopeRead, ScopeWrite, ScopeDelete, ScopeRefresh}

const (
	Prefix               = "kiln_v1_"
	randomLength         = 48
	base62Alphabet       = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	maxScopeCacheEntries = 512
)

type parsedScopes struct {
	list []string
	mask uint8
}

var (
	scopeCache    sync.Map
	scopeCacheLen atomic.Int64
)

func scopeBit(s Scope) uint8 {
	switch s {
	case ScopeRead:
		return 1 << 0
	case ScopeWrite:
		return 1 << 1
	case ScopeDelete:
		return 1 << 2
	case ScopeRefresh:
		return 1 << 3
	default:
		return 0
	}
}

func Generate() (string, error) {
	var b strings.Builder
	b.Grow(len(Prefix) + randomLength)
	b.WriteString(Prefix)
	max := big.NewInt(int64(len(base62Alphabet)))
	for range randomLength {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", err
		}
		b.WriteByte(base62Alphabet[n.Int64()])
	}
	return b.String(), nil
}

func Valid(token string) bool {
	if len(token) != len(Prefix)+randomLength || !strings.HasPrefix(token, Prefix) {
		return false
	}
	for i := len(Prefix); i < len(token); i++ {
		c := token[i]
		if (c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') {
			continue
		}
		return false
	}
	return true
}

func Digest(token string) [32]byte {
	if len(token) <= 128 {
		var buf [128]byte
		n := copy(buf[:], token)
		return sha256.Sum256(buf[:n])
	}
	return sha256.Sum256([]byte(token))
}

func Hash(token string) string {
	sum := Digest(token)
	return hex.EncodeToString(sum[:])
}

func DisplayPrefix(token string) string {
	const visible = len(Prefix) + 8
	if len(token) <= visible {
		return token
	}
	return token[:visible]
}

func NormalizeScopes(values []string) ([]string, error) {
	var mask uint8
	for _, value := range values {
		scope := Scope(strings.ToLower(strings.TrimSpace(value)))
		bit := scopeBit(scope)
		if bit == 0 {
			return nil, fmt.Errorf("unknown API token permission %q", value)
		}
		mask |= bit
	}
	if mask == 0 {
		return nil, fmt.Errorf("at least one API token permission is required")
	}
	out := make([]string, 0, 4)
	for _, scope := range AllScopes {
		if mask&scopeBit(scope) != 0 {
			out = append(out, string(scope))
		}
	}
	return out, nil
}

func EncodeScopes(values []string) (string, error) {
	normalized, err := NormalizeScopes(values)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(normalized)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func loadOrParseScopes(raw string) *parsedScopes {
	if cached, ok := scopeCache.Load(raw); ok {
		return cached.(*parsedScopes)
	}
	var values []string
	if json.Unmarshal([]byte(raw), &values) != nil {
		return nil
	}
	normalized, err := NormalizeScopes(values)
	if err != nil {
		return nil
	}
	var mask uint8
	for _, v := range normalized {
		mask |= scopeBit(Scope(v))
	}
	entry := &parsedScopes{list: normalized, mask: mask}
	if scopeCacheLen.Load() >= maxScopeCacheEntries {
		scopeCache.Clear()
		scopeCacheLen.Store(0)
	}
	if _, loaded := scopeCache.LoadOrStore(raw, entry); !loaded {
		scopeCacheLen.Add(1)
	}
	return entry
}

func DecodeScopes(raw string) []string {
	entry := loadOrParseScopes(raw)
	if entry == nil {
		return nil
	}
	return entry.list
}

func DecodeAndAllows(raw string, required Scope) ([]string, bool) {
	entry := loadOrParseScopes(raw)
	if entry == nil {
		return nil, false
	}
	bit := scopeBit(required)
	return entry.list, bit != 0 && entry.mask&bit != 0
}

func Allows(scopes []string, required Scope) bool {
	return slices.Contains(scopes, string(required))
}

func NewRow(name, note, createdBy string, scopes []string, expiresAt int64) (string, store.AdminAPITokenRow, error) {
	plain, err := Generate()
	if err != nil {
		return "", store.AdminAPITokenRow{}, err
	}
	id, err := randomID()
	if err != nil {
		return "", store.AdminAPITokenRow{}, err
	}
	scopeJSON, err := EncodeScopes(scopes)
	if err != nil {
		return "", store.AdminAPITokenRow{}, err
	}
	now := time.Now().Unix()
	row := store.AdminAPITokenRow{
		ID: id, Name: strings.TrimSpace(name), Note: strings.TrimSpace(note),
		TokenHash: Hash(plain), Prefix: DisplayPrefix(plain), ScopeJSON: scopeJSON,
		Enabled: true, CreatedBy: strings.TrimSpace(createdBy), CreatedAt: now,
		ExpiresAt: expiresAt, Revision: 1, UpdatedAt: now,
	}
	if row.Name == "" {
		row.Name = "API token"
	}
	return plain, row, nil
}

func randomID() (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
