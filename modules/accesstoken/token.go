package accesstoken

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	VersionPrefix        = "v1"
	RandomLength         = 126
	base62Alphabet       = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	maxScopeCacheEntries = 4096
)

type parsedScope struct {
	all  bool
	set  map[string]struct{}
	list []string
}

var (
	scopeCache    sync.Map
	scopeCacheLen atomic.Int64
)

func Generate() (string, error) {
	var b strings.Builder
	b.Grow(len(VersionPrefix) + RandomLength)
	b.WriteString(VersionPrefix)
	max := big.NewInt(int64(len(base62Alphabet)))
	for i := 0; i < RandomLength; i++ {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", err
		}
		b.WriteByte(base62Alphabet[n.Int64()])
	}
	return b.String(), nil
}

func Valid(token string) bool {
	if len(token) != len(VersionPrefix)+RandomLength || !strings.HasPrefix(token, VersionPrefix) {
		return false
	}
	for i := len(VersionPrefix); i < len(token); i++ {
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

func Prefix(token string) string {
	if len(token) < 10 {
		return token
	}
	return token[:10]
}

const ScopeAll = "all"

func EncodeScope(channelIDs []string) string {
	if len(channelIDs) == 0 {
		return ScopeAll
	}
	b, err := json.Marshal(channelIDs)
	if err != nil {
		return ScopeAll
	}
	return string(b)
}

func loadOrParseScope(s string) (*parsedScope, error) {
	s = strings.TrimSpace(s)
	if s == "" || s == ScopeAll {
		return &parsedScope{all: true}, nil
	}
	if cached, ok := scopeCache.Load(s); ok {
		return cached.(*parsedScope), nil
	}
	var ids []string
	if err := json.Unmarshal([]byte(s), &ids); err != nil {
		return nil, fmt.Errorf("invalid scope")
	}
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	entry := &parsedScope{set: set, list: ids}
	if scopeCacheLen.Load() >= maxScopeCacheEntries {
		scopeCache.Clear()
		scopeCacheLen.Store(0)
	}
	if _, loaded := scopeCache.LoadOrStore(s, entry); !loaded {
		scopeCacheLen.Add(1)
	}
	return entry, nil
}

func DecodeScope(s string) (all bool, ids []string, err error) {
	s = strings.TrimSpace(s)
	if s == "" || s == ScopeAll {
		return true, nil, nil
	}
	entry, err := loadOrParseScope(s)
	if err != nil {
		return false, nil, err
	}
	return entry.all, entry.list, nil
}

func AllowsChannel(scopeJSON, channelID string) bool {
	if scopeJSON == "" || scopeJSON == ScopeAll {
		return true
	}
	entry, err := loadOrParseScope(scopeJSON)
	if err != nil {
		return false
	}
	if entry.all {
		return true
	}
	_, ok := entry.set[channelID]
	return ok
}
