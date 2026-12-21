package resolver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/babywbx/kiln/modules/apperr"
	"github.com/babywbx/kiln/modules/config"
	"github.com/babywbx/kiln/modules/packager/mpd"
	"github.com/babywbx/kiln/modules/proxyegress"
)

const (
	maxResponseBytes    = 256 << 10
	maxContextBytes     = 16 << 10
	defaultSourceTTL    = 10 * time.Minute
	minSourceTTL        = 5 * time.Second
	maxSourceTTL        = 24 * time.Hour
	defaultKeyTTL       = 6 * time.Hour
	minKeyTTL           = 10 * time.Second
	maxKeyTTL           = 7 * 24 * time.Hour
	maxDynamicKeys      = 4096
	maxSourceEntries    = 2048
	authRefreshCooldown = 2 * time.Second
	keysFileStatWindow  = time.Second
)

const (
	ReasonStartup      = "startup"
	ReasonAuthRejected = "auth_rejected"
	ReasonProbe        = "probe"
)

type Options struct {
	Profiles           []config.ResolverProfile
	DefaultKeyResolver string
	StaticKeys         []config.KeyPair
	KeysFile           string
	Router             *proxyegress.Router
	AllowedHosts       map[string]struct{}
	TrustProxyDNS      bool
	UserAgent          string
	Now                func() time.Time
}

type Stats struct {
	SourceRequests   uint64 `json:"source_requests"`
	SourceCacheHits  uint64 `json:"source_cache_hits"`
	SourceErrors     uint64 `json:"source_errors"`
	KeyRequests      uint64 `json:"key_requests"`
	KeyCacheHits     uint64 `json:"key_cache_hits"`
	KeyErrors        uint64 `json:"key_errors"`
	DynamicKeysTotal int    `json:"dynamic_keys_total"`
}

type SourceQuery struct {
	Channel       config.Channel
	BaseSourceURL string
	BaseUserAgent string
	BaseHeaders   map[string]string
	Reason        string
	ForceRefresh  bool
}

type ResolvedSource struct {
	SourceURL  string
	UserAgent  string
	Headers    map[string]string
	Context    json.RawMessage
	ExpiresAt  time.Time
	ResolverID string
	Static     bool
	FromCache  bool
}

type KeyQuery struct {
	Channel     config.Channel
	SourceURL   string
	KIDs        []string
	Protections []mpd.ProtectionInfo
	Context     json.RawMessage
}

type KeyResult struct {
	Keys       []config.KeyPair
	ResolverID string
	FromCache  bool
}

type profileSnapshot struct {
	byID               map[string]config.ResolverProfile
	list               []config.ResolverProfile
	defaultKeyResolver string
	clients            map[string]*http.Client
	trustProxyDNS      bool
}

type staticKeySnap struct {
	pairs   []config.KeyPair
	byKID   map[string]config.KeyPair
	modTime time.Time
}

type dynamicKeyEntry struct {
	pair      config.KeyPair
	expiresAt time.Time
}

type sourceCacheEntry struct {
	resolved   ResolvedSource
	resolvedAt time.Time
	expiresAt  time.Time
}

type inflightCall[T any] struct {
	done chan struct{}
	val  T
	err  error
}

type Service struct {
	router       *proxyegress.Router
	allowedHosts map[string]struct{}
	userAgent    string
	keysFile     string
	now          func() time.Time

	snap     atomic.Pointer[profileSnapshot]
	reloadMu sync.Mutex
	srcGen   atomic.Uint64
	keyGen   atomic.Uint64

	staticSnap     atomic.Pointer[staticKeySnap]
	staticMu       sync.Mutex
	lastKeysStatAt atomic.Int64

	dynSnap atomic.Pointer[map[string]dynamicKeyEntry]
	dynMu   sync.Mutex

	srcMu    sync.RWMutex
	srcCache map[string]sourceCacheEntry

	sfMu       sync.Mutex
	srcFlights map[string]*inflightCall[ResolvedSource]
	keyFlights map[string]*inflightCall[map[string]dynamicKeyEntry]

	sourceRequests  atomic.Uint64
	sourceCacheHits atomic.Uint64
	sourceErrors    atomic.Uint64
	keyRequests     atomic.Uint64
	keyCacheHits    atomic.Uint64
	keyErrors       atomic.Uint64
}

func New(opts Options) *Service {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	ua := strings.TrimSpace(opts.UserAgent)
	if ua == "" {
		ua = "Kiln/Resolver"
	}
	s := &Service{
		router:       opts.Router,
		allowedHosts: opts.AllowedHosts,
		userAgent:    ua,
		keysFile:     strings.TrimSpace(opts.KeysFile),
		now:          nowFn,
		srcCache:     make(map[string]sourceCacheEntry),
		srcFlights:   make(map[string]*inflightCall[ResolvedSource]),
		keyFlights:   make(map[string]*inflightCall[map[string]dynamicKeyEntry]),
	}
	s.storeStaticKeys(opts.StaticKeys, time.Time{})
	if s.keysFile != "" {
		if len(opts.StaticKeys) == 0 {
			_ = s.reloadKeysFile()
		} else if fi, err := os.Stat(s.keysFile); err == nil {
			s.storeStaticKeys(opts.StaticKeys, fi.ModTime())
			s.lastKeysStatAt.Store(nowFn().UnixNano())
		}
	}
	emptyDyn := make(map[string]dynamicKeyEntry)
	s.dynSnap.Store(&emptyDyn)
	s.Reload(opts.Profiles, opts.DefaultKeyResolver, opts.TrustProxyDNS)
	return s
}

func (s *Service) storeStaticKeys(pairs []config.KeyPair, modTime time.Time) {
	cloned := make([]config.KeyPair, 0, len(pairs))
	byKID := make(map[string]config.KeyPair, len(pairs))
	for _, p := range pairs {
		nk := config.NormalizeKID(p.KID)
		if nk == "" {
			continue
		}
		norm := config.KeyPair{KID: nk, Key: strings.ToLower(strings.TrimSpace(p.Key))}
		if _, exists := byKID[nk]; !exists {
			cloned = append(cloned, norm)
		}
		byKID[nk] = norm
	}
	s.staticSnap.Store(&staticKeySnap{
		pairs:   cloned,
		byKID:   byKID,
		modTime: modTime,
	})
}

func (s *Service) reloadKeysFile() error {
	if s.keysFile == "" {
		return nil
	}
	s.staticMu.Lock()
	defer s.staticMu.Unlock()
	fi, err := os.Stat(s.keysFile)
	if err != nil {
		return err
	}
	pairs, err := config.LoadKeysFile(s.keysFile)
	if err != nil {
		return err
	}
	s.storeStaticKeys(pairs, fi.ModTime())
	s.lastKeysStatAt.Store(s.now().UnixNano())
	return nil
}

func (s *Service) maybeRefreshKeysFile() {
	if s.keysFile == "" {
		return
	}
	nowNano := s.now().UnixNano()
	prev := s.lastKeysStatAt.Load()
	if nowNano-prev < int64(keysFileStatWindow) {
		return
	}
	if !s.lastKeysStatAt.CompareAndSwap(prev, nowNano) {
		return
	}
	fi, err := os.Stat(s.keysFile)
	if err != nil {
		return
	}
	cur := s.staticSnap.Load()
	if cur != nil && !cur.modTime.IsZero() && fi.ModTime().Equal(cur.modTime) {
		return
	}
	_ = s.reloadKeysFile()
}

func (s *Service) Reload(profiles []config.ResolverProfile, defaultKeyResolver string, trustProxyDNS bool) {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	byID := make(map[string]config.ResolverProfile, len(profiles))
	list := make([]config.ResolverProfile, 0, len(profiles))
	for _, p := range profiles {
		p = config.NormalizeResolverProfile(p)
		if p.ID == "" {
			continue
		}
		if len(p.Headers) > 0 {
			p.Headers = maps.Clone(p.Headers)
		}
		byID[p.ID] = p
		list = append(list, p)
	}
	s.swapSnapshot(&profileSnapshot{
		byID:               byID,
		list:               list,
		defaultKeyResolver: strings.TrimSpace(defaultKeyResolver),
		clients:            s.buildClients(list, trustProxyDNS),
		trustProxyDNS:      trustProxyDNS,
	})
	s.srcMu.Lock()
	s.srcGen.Add(1)
	clear(s.srcCache)
	s.srcMu.Unlock()
	s.dynMu.Lock()
	s.keyGen.Add(1)
	emptyDyn := make(map[string]dynamicKeyEntry)
	s.dynSnap.Store(&emptyDyn)
	s.dynMu.Unlock()
}

func (s *Service) RefreshTransports() {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	cur := s.snap.Load()
	if cur == nil {
		return
	}
	next := *cur
	next.clients = s.buildClients(cur.list, cur.trustProxyDNS)
	s.swapSnapshot(&next)
}

func (s *Service) buildClients(list []config.ResolverProfile, trustProxyDNS bool) map[string]*http.Client {
	clients := make(map[string]*http.Client, len(list)+1)
	for _, p := range list {
		if _, ok := clients[p.Proxy]; ok {
			continue
		}
		if client, err := s.buildHTTPClient(p.Proxy, trustProxyDNS); err == nil {
			clients[p.Proxy] = client
		}
	}
	if _, ok := clients["direct"]; !ok {
		if client, err := s.buildHTTPClient("direct", trustProxyDNS); err == nil {
			clients["direct"] = client
		}
	}
	return clients
}

func (s *Service) swapSnapshot(next *profileSnapshot) {
	if old := s.snap.Swap(next); old != nil {
		for _, c := range old.clients {
			c.CloseIdleConnections()
		}
	}
}

func (s *Service) Close() {
	old := s.snap.Swap(nil)
	if old != nil {
		for _, c := range old.clients {
			c.CloseIdleConnections()
		}
	}
}

func (s *Service) Stats() Stats {
	now := s.now()
	dynCount := 0
	if m := s.dynSnap.Load(); m != nil {
		for _, entry := range *m {
			if entry.expiresAt.IsZero() || now.Before(entry.expiresAt) {
				dynCount++
			}
		}
	}
	return Stats{
		SourceRequests:   s.sourceRequests.Load(),
		SourceCacheHits:  s.sourceCacheHits.Load(),
		SourceErrors:     s.sourceErrors.Load(),
		KeyRequests:      s.keyRequests.Load(),
		KeyCacheHits:     s.keyCacheHits.Load(),
		KeyErrors:        s.keyErrors.Load(),
		DynamicKeysTotal: dynCount,
	}
}

func (s *Service) HasSourceResolver(ch config.Channel) bool {
	_, ok := s.sourceProfileFor(ch)
	return ok
}

func (s *Service) HasKeyResolver(ch config.Channel) bool {
	_, ok := s.keyProfileFor(ch)
	return ok
}

func (s *Service) AllKnownKeys() []config.KeyPair {
	s.maybeRefreshKeysFile()
	now := s.now()
	var staticPairs []config.KeyPair
	if st := s.staticSnap.Load(); st != nil {
		staticPairs = st.pairs
	}
	dyn := s.dynSnap.Load()
	if dyn == nil || len(*dyn) == 0 {
		return slices.Clone(staticPairs)
	}
	merged := make(map[string]config.KeyPair, len(staticPairs)+len(*dyn))
	order := make([]string, 0, len(staticPairs)+len(*dyn))
	for _, p := range staticPairs {
		merged[p.KID] = p
		order = append(order, p.KID)
	}
	dynKeys := make([]string, 0, len(*dyn))
	for kid, entry := range *dyn {
		if !entry.expiresAt.IsZero() && !now.Before(entry.expiresAt) {
			continue
		}
		if _, exists := merged[kid]; !exists {
			dynKeys = append(dynKeys, kid)
		}
		merged[kid] = entry.pair
	}
	slices.Sort(dynKeys)
	order = append(order, dynKeys...)
	out := make([]config.KeyPair, 0, len(order))
	for _, kid := range order {
		out = append(out, merged[kid])
	}
	return out
}

func (s *Service) sourceProfileFor(ch config.Channel) (config.ResolverProfile, bool) {
	id := strings.TrimSpace(ch.Resolver)
	if id == "" {
		return config.ResolverProfile{}, false
	}
	snap := s.snap.Load()
	if snap == nil {
		return config.ResolverProfile{}, false
	}
	p, ok := snap.byID[id]
	if !ok || p.Disabled || p.SourceURL == "" {
		return config.ResolverProfile{}, false
	}
	return p, true
}

func (s *Service) keyProfileFor(ch config.Channel) (config.ResolverProfile, bool) {
	snap := s.snap.Load()
	if snap == nil {
		return config.ResolverProfile{}, false
	}
	if id := strings.TrimSpace(ch.Resolver); id != "" {
		if p, ok := snap.byID[id]; ok && !p.Disabled && p.KeyURL != "" {
			return p, true
		}
	}
	if snap.defaultKeyResolver != "" {
		if p, ok := snap.byID[snap.defaultKeyResolver]; ok && !p.Disabled && p.KeyURL != "" {
			return p, true
		}
	}
	return config.ResolverProfile{}, false
}

func (s *Service) ResolveSource(ctx context.Context, q SourceQuery) (ResolvedSource, error) {
	gen := s.srcGen.Load()
	profile, ok := s.sourceProfileFor(q.Channel)
	if !ok {
		return ResolvedSource{
			SourceURL: q.BaseSourceURL,
			UserAgent: q.BaseUserAgent,
			Headers:   cloneMap(q.BaseHeaders),
			Static:    true,
		}, nil
	}
	return s.resolveSource(ctx, profile, q, gen)
}

func (s *Service) ResolveSourceWithProfile(ctx context.Context, profile config.ResolverProfile, q SourceQuery) (ResolvedSource, error) {
	return s.resolveSource(ctx, profile, q, s.srcGen.Load())
}

func (s *Service) resolveSource(ctx context.Context, profile config.ResolverProfile, q SourceQuery, gen uint64) (ResolvedSource, error) {
	profile = config.NormalizeResolverProfile(profile)
	if profile.SourceURL == "" {
		return ResolvedSource{
			SourceURL: q.BaseSourceURL,
			UserAgent: q.BaseUserAgent,
			Headers:   cloneMap(q.BaseHeaders),
			Static:    true,
		}, nil
	}
	if q.Reason == ReasonProbe {
		return s.executeSourceRequest(ctx, profile, q)
	}
	cacheKey := sourceCacheKey(q, profile.ID)
	if out, ok := s.cachedSource(cacheKey, q); ok {
		return out, nil
	}
	sfKey := strconv.FormatUint(gen, 10) + "\x00" + cacheKey
	val, err := joinFlight(ctx, &s.sfMu, s.srcFlights, sfKey, func(runCtx context.Context) (ResolvedSource, error) {
		if out, ok := s.cachedSource(cacheKey, q); ok {
			return out, nil
		}
		res, err := s.executeSourceRequest(runCtx, profile, q)
		if err == nil {
			s.storeSource(cacheKey, res, gen)
		}
		return res, err
	})
	if err != nil {
		return ResolvedSource{}, err
	}
	return cloneResolvedSource(val), nil
}

func sourceCacheKey(q SourceQuery, profileID string) string {
	var b strings.Builder
	b.WriteString(q.Channel.ID)
	b.WriteByte(0)
	b.WriteString(profileID)
	b.WriteByte(0)
	b.WriteString(q.BaseSourceURL)
	b.WriteByte(0)
	b.WriteString(q.BaseUserAgent)
	if len(q.BaseHeaders) > 0 {
		for _, k := range slices.Sorted(maps.Keys(q.BaseHeaders)) {
			b.WriteByte(0)
			b.WriteString(k)
			b.WriteByte(1)
			b.WriteString(q.BaseHeaders[k])
		}
	}
	return b.String()
}

func (s *Service) cachedSource(key string, q SourceQuery) (ResolvedSource, bool) {
	now := s.now()
	s.srcMu.RLock()
	cached, found := s.srcCache[key]
	s.srcMu.RUnlock()
	if !found || !now.Before(cached.expiresAt) {
		return ResolvedSource{}, false
	}
	if q.ForceRefresh && (q.Reason != ReasonAuthRejected || now.Sub(cached.resolvedAt) >= authRefreshCooldown) {
		return ResolvedSource{}, false
	}
	s.sourceCacheHits.Add(1)
	out := cloneResolvedSource(cached.resolved)
	out.FromCache = true
	return out, true
}

func (s *Service) storeSource(key string, res ResolvedSource, gen uint64) {
	s.srcMu.Lock()
	defer s.srcMu.Unlock()
	if s.srcGen.Load() != gen {
		return
	}
	if len(s.srcCache) >= maxSourceEntries {
		s.evictSourceCacheLocked(s.now())
	}
	s.srcCache[key] = sourceCacheEntry{
		resolved:   cloneResolvedSource(res),
		resolvedAt: s.now(),
		expiresAt:  res.ExpiresAt,
	}
}

func joinFlight[T any](ctx context.Context, mu *sync.Mutex, flights map[string]*inflightCall[T], key string, run func(context.Context) (T, error)) (T, error) {
	mu.Lock()
	call, ok := flights[key]
	if !ok {
		call = &inflightCall[T]{done: make(chan struct{})}
		flights[key] = call
		detached := context.WithoutCancel(ctx)
		go func() {
			defer func() {
				if r := recover(); r != nil {
					call.err = apperr.Internal(fmt.Errorf("resolver panic: %v", r))
				}
				mu.Lock()
				delete(flights, key)
				mu.Unlock()
				close(call.done)
			}()
			call.val, call.err = run(detached)
		}()
	}
	mu.Unlock()
	select {
	case <-call.done:
		return call.val, call.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

func (s *Service) InvalidateSource(channelID string) {
	prefix := channelID + "\x00"
	s.srcMu.Lock()
	s.srcGen.Add(1)
	for k := range s.srcCache {
		if strings.HasPrefix(k, prefix) {
			delete(s.srcCache, k)
		}
	}
	s.srcMu.Unlock()
}

func (s *Service) evictSourceCacheLocked(now time.Time) {
	var oldestKey string
	var oldestTime time.Time
	for k, v := range s.srcCache {
		if !now.Before(v.expiresAt) {
			delete(s.srcCache, k)
			continue
		}
		if oldestKey == "" || v.resolvedAt.Before(oldestTime) {
			oldestKey = k
			oldestTime = v.resolvedAt
		}
	}
	if len(s.srcCache) >= maxSourceEntries && oldestKey != "" {
		delete(s.srcCache, oldestKey)
	}
}

type sourceRequestPayload struct {
	Version   int               `json:"version"`
	ChannelID string            `json:"channel_id"`
	Title     string            `json:"channel_title,omitempty"`
	Ingress   string            `json:"ingress"`
	SourceURL string            `json:"source_url"`
	UserAgent string            `json:"user_agent,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
	Reason    string            `json:"reason"`
}

type sourceResponsePayload struct {
	SourceURL     string             `json:"source_url,omitempty"`
	UserAgent     string             `json:"user_agent,omitempty"`
	Headers       map[string]*string `json:"headers,omitempty"`
	RemoveHeaders []string           `json:"remove_headers,omitempty"`
	ExpiresAt     string             `json:"expires_at,omitempty"`
	TTLSec        int                `json:"ttl_sec,omitempty"`
	Context       json.RawMessage    `json:"context,omitempty"`
}

func (s *Service) executeSourceRequest(ctx context.Context, profile config.ResolverProfile, q SourceQuery) (ResolvedSource, error) {
	s.sourceRequests.Add(1)
	reason := q.Reason
	if reason == "" {
		reason = ReasonStartup
	}
	payload := sourceRequestPayload{
		Version:   1,
		ChannelID: q.Channel.ID,
		Title:     q.Channel.Title,
		Ingress:   q.Channel.Ingress,
		SourceURL: q.BaseSourceURL,
		UserAgent: q.BaseUserAgent,
		Headers:   q.BaseHeaders,
		Reason:    reason,
	}
	rawResp, err := s.postJSON(ctx, profile, q.Channel.ID, profile.SourceURL, payload)
	if err != nil {
		s.sourceErrors.Add(1)
		return ResolvedSource{}, err
	}
	var parsed sourceResponsePayload
	if err := json.Unmarshal(rawResp, &parsed); err != nil {
		s.sourceErrors.Add(1)
		return ResolvedSource{}, apperr.Wrap(apperr.CodeUpstream, http.StatusBadGateway, "decode source resolver response", err)
	}

	finalURL := strings.TrimSpace(parsed.SourceURL)
	if finalURL == "" {
		finalURL = q.BaseSourceURL
	}
	if err := config.ValidateSourceURL(finalURL); err != nil {
		s.sourceErrors.Add(1)
		return ResolvedSource{}, apperr.Wrap(apperr.CodeUpstream, http.StatusBadGateway, "source resolver returned invalid source_url", err)
	}

	ua := strings.TrimSpace(parsed.UserAgent)
	if ua == "" {
		ua = q.BaseUserAgent
	}
	if containsCRLF(ua) {
		s.sourceErrors.Add(1)
		return ResolvedSource{}, apperr.New(apperr.CodeUpstream, http.StatusBadGateway, "source resolver returned invalid user_agent")
	}

	mergedHeaders := cloneMap(q.BaseHeaders)
	for _, rm := range parsed.RemoveHeaders {
		deleteFoldHeader(mergedHeaders, rm)
	}
	for k, v := range parsed.Headers {
		name := strings.TrimSpace(k)
		if name == "" || containsCRLF(name) {
			s.sourceErrors.Add(1)
			return ResolvedSource{}, apperr.New(apperr.CodeUpstream, http.StatusBadGateway, "source resolver returned invalid header name")
		}
		if v == nil {
			deleteFoldHeader(mergedHeaders, name)
			continue
		}
		if containsCRLF(*v) {
			s.sourceErrors.Add(1)
			return ResolvedSource{}, apperr.New(apperr.CodeUpstream, http.StatusBadGateway, "source resolver returned invalid header value")
		}
		if mergedHeaders == nil {
			mergedHeaders = make(map[string]string, len(parsed.Headers))
		}
		deleteFoldHeader(mergedHeaders, name)
		mergedHeaders[name] = *v
	}

	now := s.now()
	expiresAt := computeExpiry(now, parsed.ExpiresAt, parsed.TTLSec, defaultSourceTTL, minSourceTTL, maxSourceTTL)

	var rawCtx json.RawMessage
	if len(parsed.Context) > 0 && string(bytes.TrimSpace(parsed.Context)) != "null" {
		if len(parsed.Context) > maxContextBytes {
			s.sourceErrors.Add(1)
			return ResolvedSource{}, apperr.New(apperr.CodeUpstream, http.StatusBadGateway, "source resolver context exceeds size limit")
		}
		rawCtx = slices.Clone(parsed.Context)
	}

	return ResolvedSource{
		SourceURL:  finalURL,
		UserAgent:  ua,
		Headers:    mergedHeaders,
		Context:    rawCtx,
		ExpiresAt:  expiresAt,
		ResolverID: profile.ID,
	}, nil
}

func (s *Service) ResolveKeys(ctx context.Context, q KeyQuery) (KeyResult, error) {
	gen := s.keyGen.Load()
	profile, hasProfile := s.keyProfileFor(q.Channel)
	return s.resolveKeysInternal(ctx, profile, hasProfile, q, true, gen)
}

func (s *Service) ResolveKeysWithProfile(ctx context.Context, profile config.ResolverProfile, q KeyQuery) (KeyResult, error) {
	profile = config.NormalizeResolverProfile(profile)
	return s.resolveKeysInternal(ctx, profile, profile.KeyURL != "", q, false, s.keyGen.Load())
}

func (s *Service) resolveKeysInternal(ctx context.Context, profile config.ResolverProfile, hasProfile bool, q KeyQuery, cacheable bool, gen uint64) (KeyResult, error) {
	wanted := normalizeUniqueKIDs(q.KIDs)
	if len(wanted) == 0 {
		return KeyResult{Keys: s.AllKnownKeys()}, nil
	}

	now := s.now()
	found := make(map[string]config.KeyPair, len(wanted))
	var missing []string

	staticSnap := s.staticSnap.Load()
	dynMap := s.dynSnap.Load()
	if !cacheable && hasProfile {
		staticSnap, dynMap = nil, nil
	}

	for _, kid := range wanted {
		if staticSnap != nil {
			if pair, ok := staticSnap.byKID[kid]; ok {
				found[kid] = pair
				continue
			}
		}
		if dynMap != nil {
			if entry, ok := (*dynMap)[kid]; ok && (entry.expiresAt.IsZero() || now.Before(entry.expiresAt)) {
				found[kid] = entry.pair
				continue
			}
		}
		missing = append(missing, kid)
	}

	if len(missing) > 0 && s.keysFile != "" && staticSnap != nil {
		s.maybeRefreshKeysFile()
		if refreshed := s.staticSnap.Load(); refreshed != nil && refreshed != staticSnap {
			rem := missing[:0]
			for _, kid := range missing {
				if pair, ok := refreshed.byKID[kid]; ok {
					found[kid] = pair
				} else {
					rem = append(rem, kid)
				}
			}
			missing = rem
		}
	}

	if len(missing) == 0 {
		s.keyCacheHits.Add(1)
		out := make([]config.KeyPair, 0, len(wanted))
		for _, kid := range wanted {
			out = append(out, found[kid])
		}
		return KeyResult{Keys: out, FromCache: true}, nil
	}

	if !hasProfile {
		out := make([]config.KeyPair, 0, len(found))
		for _, kid := range wanted {
			if pair, ok := found[kid]; ok {
				out = append(out, pair)
			}
		}
		return KeyResult{Keys: out, FromCache: true}, nil
	}

	slices.Sort(missing)
	var resolvedEntries map[string]dynamicKeyEntry
	var err error
	if cacheable {
		sfKey := strconv.FormatUint(gen, 10) + "\x00" + profile.ID + "\x00" + q.Channel.ID + "\x00" + strings.Join(missing, ",")
		resolvedEntries, err = joinFlight(ctx, &s.sfMu, s.keyFlights, sfKey, func(runCtx context.Context) (map[string]dynamicKeyEntry, error) {
			if hit := s.cachedDynamicKeys(missing); hit != nil {
				return hit, nil
			}
			entries, err := s.executeKeyRequest(runCtx, profile, q, missing)
			if err == nil && len(entries) > 0 {
				s.storeDynamicKeys(entries, gen)
			}
			return entries, err
		})
	} else {
		resolvedEntries, err = s.executeKeyRequest(ctx, profile, q, missing)
	}
	if err != nil {
		return KeyResult{}, err
	}
	for kid, entry := range resolvedEntries {
		found[kid] = entry.pair
	}
	out := make([]config.KeyPair, 0, len(wanted))
	for _, kid := range wanted {
		pair, ok := found[kid]
		if !ok {
			return KeyResult{}, apperr.New(apperr.CodeUpstream, http.StatusBadGateway, fmt.Sprintf("key resolver did not return KID %s", kid))
		}
		out = append(out, pair)
	}
	return KeyResult{Keys: out, ResolverID: profile.ID}, nil
}

func (s *Service) cachedDynamicKeys(kids []string) map[string]dynamicKeyEntry {
	dyn := s.dynSnap.Load()
	if dyn == nil {
		return nil
	}
	now := s.now()
	out := make(map[string]dynamicKeyEntry, len(kids))
	for _, kid := range kids {
		entry, ok := (*dyn)[kid]
		if !ok || (!entry.expiresAt.IsZero() && !now.Before(entry.expiresAt)) {
			return nil
		}
		out[kid] = entry
	}
	return out
}

func (s *Service) storeDynamicKeys(entries map[string]dynamicKeyEntry, gen uint64) {
	s.dynMu.Lock()
	defer s.dynMu.Unlock()
	if s.keyGen.Load() != gen {
		return
	}
	now := s.now()
	prev := s.dynSnap.Load()
	next := make(map[string]dynamicKeyEntry, len(entries)+lenMap(prev))
	if prev != nil {
		for k, v := range *prev {
			if v.expiresAt.IsZero() || now.Before(v.expiresAt) {
				next[k] = v
			}
		}
	}
	for k, v := range entries {
		next[k] = v
	}
	for len(next) > maxDynamicKeys {
		var oldestKey string
		var oldestExp time.Time
		for k, v := range next {
			if oldestKey == "" || v.expiresAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = v.expiresAt
			}
		}
		if oldestKey == "" {
			break
		}
		delete(next, oldestKey)
	}
	s.dynSnap.Store(&next)
}

type psshEntry struct {
	SchemeIDURI string `json:"scheme_id_uri"`
	DefaultKID  string `json:"default_kid,omitempty"`
	Value       string `json:"value"`
}

type keyRequestPayload struct {
	Version     int                  `json:"version"`
	ChannelID   string               `json:"channel_id"`
	SourceURL   string               `json:"source_url,omitempty"`
	KIDs        []string             `json:"kids"`
	PSSH        []psshEntry          `json:"pssh,omitempty"`
	Protections []mpd.ProtectionInfo `json:"protections,omitempty"`
	Context     json.RawMessage      `json:"context,omitempty"`
}

type keyItemPayload struct {
	KID string `json:"kid"`
	Key string `json:"key"`
}

type keyResponsePayload struct {
	Keys      json.RawMessage   `json:"keys,omitempty"`
	KeysMap   map[string]string `json:"keys_map,omitempty"`
	KeysText  string            `json:"keys_text,omitempty"`
	ExpiresAt string            `json:"expires_at,omitempty"`
	TTLSec    int               `json:"ttl_sec,omitempty"`
}

func (s *Service) executeKeyRequest(ctx context.Context, profile config.ResolverProfile, q KeyQuery, missing []string) (map[string]dynamicKeyEntry, error) {
	s.keyRequests.Add(1)
	var psshList []psshEntry
	for _, p := range q.Protections {
		if p.PSSH != "" {
			psshList = append(psshList, psshEntry{
				SchemeIDURI: p.SchemeIDURI,
				DefaultKID:  p.DefaultKID,
				Value:       p.PSSH,
			})
		}
	}
	payload := keyRequestPayload{
		Version:     1,
		ChannelID:   q.Channel.ID,
		SourceURL:   q.SourceURL,
		KIDs:        missing,
		PSSH:        psshList,
		Protections: q.Protections,
		Context:     q.Context,
	}
	rawResp, err := s.postJSON(ctx, profile, q.Channel.ID, profile.KeyURL, payload)
	if err != nil {
		s.keyErrors.Add(1)
		return nil, err
	}
	var parsed keyResponsePayload
	if err := json.Unmarshal(rawResp, &parsed); err != nil {
		text := strings.TrimSpace(string(rawResp))
		if pairs, textErr := config.ParseKeys(text); textErr == nil {
			expiresAt := s.now().Add(defaultKeyTTL)
			out := make(map[string]dynamicKeyEntry, len(pairs))
			for _, p := range pairs {
				nk := config.NormalizeKID(p.KID)
				out[nk] = dynamicKeyEntry{
					pair:      config.KeyPair{KID: nk, Key: strings.ToLower(p.Key)},
					expiresAt: expiresAt,
				}
			}
			if err := verifyKIDCoverage(missing, out); err != nil {
				s.keyErrors.Add(1)
				return nil, err
			}
			return requestedKIDs(out, missing), nil
		}
		s.keyErrors.Add(1)
		return nil, apperr.Wrap(apperr.CodeUpstream, http.StatusBadGateway, "decode key resolver response", err)
	}

	expiresAt := computeExpiry(s.now(), parsed.ExpiresAt, parsed.TTLSec, defaultKeyTTL, minKeyTTL, maxKeyTTL)
	out := make(map[string]dynamicKeyEntry, len(missing))
	addPair := func(rawKID, rawKey string) error {
		pair, err := config.ParseKeyPair(rawKID, rawKey)
		if err != nil {
			return apperr.Wrap(apperr.CodeUpstream, http.StatusBadGateway, "key resolver returned invalid kid:key", err)
		}
		nk := config.NormalizeKID(pair.KID)
		nkVal := strings.ToLower(strings.TrimSpace(pair.Key))
		if prev, exists := out[nk]; exists && prev.pair.Key != nkVal {
			return apperr.New(apperr.CodeUpstream, http.StatusBadGateway, "key resolver returned conflicting keys for KID "+nk)
		}
		out[nk] = dynamicKeyEntry{
			pair:      config.KeyPair{KID: nk, Key: nkVal},
			expiresAt: expiresAt,
		}
		return nil
	}

	if rawKeys := bytes.TrimSpace(parsed.Keys); len(rawKeys) > 0 && !bytes.Equal(rawKeys, []byte("null")) {
		var items []keyItemPayload
		var strItems []string
		var mapItems map[string]string
		switch {
		case json.Unmarshal(rawKeys, &items) == nil:
			for _, item := range items {
				if strings.Contains(item.KID, ":") && item.Key == "" {
					k, v, _ := strings.Cut(item.KID, ":")
					if err := addPair(k, v); err != nil {
						s.keyErrors.Add(1)
						return nil, err
					}
					continue
				}
				if err := addPair(item.KID, item.Key); err != nil {
					s.keyErrors.Add(1)
					return nil, err
				}
			}
		case json.Unmarshal(rawKeys, &strItems) == nil:
			for _, entry := range strItems {
				k, v, ok := strings.Cut(strings.TrimSpace(entry), ":")
				if !ok {
					s.keyErrors.Add(1)
					return nil, apperr.New(apperr.CodeUpstream, http.StatusBadGateway, "key resolver returned malformed kid:key string")
				}
				if err := addPair(k, v); err != nil {
					s.keyErrors.Add(1)
					return nil, err
				}
			}
		case json.Unmarshal(rawKeys, &mapItems) == nil:
			for k, v := range mapItems {
				if err := addPair(k, v); err != nil {
					s.keyErrors.Add(1)
					return nil, err
				}
			}
		default:
			s.keyErrors.Add(1)
			return nil, apperr.New(apperr.CodeUpstream, http.StatusBadGateway, "decode key resolver keys field")
		}
	}
	for k, v := range parsed.KeysMap {
		if err := addPair(k, v); err != nil {
			s.keyErrors.Add(1)
			return nil, err
		}
	}
	if strings.TrimSpace(parsed.KeysText) != "" {
		for _, part := range strings.FieldsFunc(parsed.KeysText, func(r rune) bool { return r == '\n' || r == '\r' || r == ',' }) {
			part = strings.TrimSpace(part)
			if part == "" || strings.HasPrefix(part, "#") {
				continue
			}
			k, v, ok := strings.Cut(part, ":")
			if !ok {
				s.keyErrors.Add(1)
				return nil, apperr.New(apperr.CodeUpstream, http.StatusBadGateway, "key resolver returned malformed keys_text")
			}
			if err := addPair(k, v); err != nil {
				s.keyErrors.Add(1)
				return nil, err
			}
		}
	}
	if err := verifyKIDCoverage(missing, out); err != nil {
		s.keyErrors.Add(1)
		return nil, err
	}
	return requestedKIDs(out, missing), nil
}

func requestedKIDs(resolved map[string]dynamicKeyEntry, kids []string) map[string]dynamicKeyEntry {
	out := make(map[string]dynamicKeyEntry, len(kids))
	for _, kid := range kids {
		out[kid] = resolved[kid]
	}
	return out
}

func verifyKIDCoverage(missing []string, resolved map[string]dynamicKeyEntry) error {
	for _, kid := range missing {
		if _, ok := resolved[kid]; !ok {
			return apperr.New(apperr.CodeUpstream, http.StatusBadGateway, fmt.Sprintf("key resolver did not return requested KID %s", kid))
		}
	}
	return nil
}

func (s *Service) postJSON(ctx context.Context, profile config.ResolverProfile, channelID, targetURL string, payload any) ([]byte, error) {
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, apperr.Internal(err)
	}
	timeout := time.Duration(profile.TimeoutMS) * time.Millisecond
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if profile.Proxy == "auto" && channelID != "" {
		reqCtx = proxyegress.WithChannelID(reqCtx, channelID)
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, targetURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, apperr.Wrap(apperr.CodeInvalid, http.StatusBadRequest, "invalid resolver url", err)
	}
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(bodyBytes)), nil
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/plain;q=0.8")
	req.Header.Set("User-Agent", s.userAgent)
	for k, v := range profile.Headers {
		req.Header.Set(k, v)
	}

	client, cleanup, err := s.clientForProfile(profile)
	if err != nil {
		return nil, apperr.Wrap(apperr.CodeUpstream, http.StatusBadGateway, "resolver transport unavailable", err)
	}
	if cleanup != nil {
		defer cleanup()
	}

	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
			return nil, apperr.Wrap(apperr.CodeUpstream, http.StatusGatewayTimeout, "resolver request timed out", err)
		}
		return nil, apperr.Wrap(apperr.CodeUpstream, http.StatusBadGateway, "resolver request failed", err)
	}
	defer resp.Body.Close()

	limited := io.LimitReader(resp.Body, maxResponseBytes+1)
	respBytes, err := io.ReadAll(limited)
	if err != nil {
		return nil, apperr.Wrap(apperr.CodeUpstream, http.StatusBadGateway, "read resolver response", err)
	}
	if len(respBytes) > maxResponseBytes {
		return nil, apperr.New(apperr.CodeUpstream, http.StatusBadGateway, "resolver response exceeds size limit")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, apperr.New(apperr.CodeUpstream, http.StatusBadGateway, fmt.Sprintf("resolver returned status %d", resp.StatusCode))
	}
	return respBytes, nil
}

func (s *Service) clientForProfile(profile config.ResolverProfile) (*http.Client, func(), error) {
	proxyMode := strings.TrimSpace(profile.Proxy)
	if proxyMode == "" {
		proxyMode = "direct"
	}
	snap := s.snap.Load()
	if snap != nil {
		if c, ok := snap.clients[proxyMode]; ok && c != nil {
			return c, nil, nil
		}
	}
	trustDNS := false
	if snap != nil {
		trustDNS = snap.trustProxyDNS
	}
	c, err := s.buildHTTPClient(proxyMode, trustDNS)
	if err != nil {
		return nil, nil, err
	}
	return c, c.CloseIdleConnections, nil
}

func defaultBaseTransport() *http.Transport {
	return &http.Transport{
		Proxy:           nil,
		TLSClientConfig: proxyegress.UpstreamTLSConfig(),
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   proxyegress.UpstreamIdleConnsPerHost(),
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
	}
}

func (s *Service) buildHTTPClient(proxyMode string, trustProxyDNS bool) (*http.Client, error) {
	var rt http.RoundTripper
	switch proxyMode {
	case "", "direct":
		if s.router != nil {
			c, err := s.router.ClientForProxy("direct", 0)
			if err != nil {
				return nil, err
			}
			base, ok := c.Transport.(*http.Transport)
			if !ok {
				return nil, errors.New("unsupported resolver transport")
			}
			rt = proxyegress.NewPinnedTransport(base, nil, "", s.allowedHosts)
		} else {
			rt = proxyegress.NewPinnedTransport(defaultBaseTransport(), nil, "", s.allowedHosts)
		}
	case "auto":
		rt = proxyegress.NewPinnedTransport(defaultBaseTransport(), s.router, "", s.allowedHosts)
	default:
		if s.router == nil {
			return nil, errors.New("egress router is unavailable")
		}
		c, err := s.router.ClientForProxy(proxyMode, 0)
		if err != nil {
			return nil, err
		}
		base, ok := c.Transport.(*http.Transport)
		if !ok {
			return nil, errors.New("unsupported resolver transport")
		}
		if trustProxyDNS {
			rt = proxyegress.NewTrustedProxyTransport(base, s.allowedHosts)
		} else {
			rt = proxyegress.NewPinnedTransport(base, nil, "", s.allowedHosts)
		}
	}
	return &http.Client{
		Transport: rt,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 4 {
				return errors.New("stopped after 4 redirects")
			}
			if len(via) > 0 && !redirectAllowed(req.URL, via[0].URL) {
				return errors.New("resolver redirect to another origin refused")
			}
			return nil
		},
	}, nil
}

func redirectAllowed(next, first *url.URL) bool {
	if sameOrigin(next, first) {
		return true
	}
	return next != nil && first != nil &&
		strings.EqualFold(first.Scheme, "http") && strings.EqualFold(next.Scheme, "https") &&
		strings.EqualFold(next.Hostname(), first.Hostname()) && (next.Port() == "" || next.Port() == "443")
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(effectiveHostPort(a), effectiveHostPort(b))
}

func effectiveHostPort(u *url.URL) string {
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "http":
			port = "80"
		case "https":
			port = "443"
		}
	}
	return strings.ToLower(u.Hostname()) + ":" + port
}

func computeExpiry(now time.Time, rawExpiresAt string, ttlSec int, defTTL, minTTL, maxTTL time.Duration) time.Time {
	if s := strings.TrimSpace(rawExpiresAt); s != "" {
		if parsed, err := time.Parse(time.RFC3339, s); err == nil {
			rem := parsed.Sub(now)
			if rem < minTTL {
				return now.Add(minTTL)
			}
			if rem > maxTTL {
				return now.Add(maxTTL)
			}
			return parsed
		}
	}
	if ttlSec > 0 {
		d := time.Duration(ttlSec) * time.Second
		if d < minTTL {
			d = minTTL
		} else if d > maxTTL {
			d = maxTTL
		}
		return now.Add(d)
	}
	return now.Add(defTTL)
}

func normalizeUniqueKIDs(kids []string) []string {
	if len(kids) == 0 {
		return nil
	}
	out := make([]string, 0, len(kids))
	seen := make(map[string]struct{}, len(kids))
	for _, raw := range kids {
		k := config.NormalizeKID(raw)
		if len(k) != 32 {
			continue
		}
		if _, exists := seen[k]; !exists {
			seen[k] = struct{}{}
			out = append(out, k)
		}
	}
	return out
}

func cloneMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	return maps.Clone(m)
}

func cloneResolvedSource(r ResolvedSource) ResolvedSource {
	r.Headers = cloneMap(r.Headers)
	if len(r.Context) > 0 {
		r.Context = slices.Clone(r.Context)
	}
	return r
}

func deleteFoldHeader(m map[string]string, target string) {
	if len(m) == 0 {
		return
	}
	for k := range m {
		if strings.EqualFold(k, target) {
			delete(m, k)
		}
	}
}

func containsCRLF(s string) bool {
	return strings.ContainsAny(s, "\r\n")
}

func lenMap[K comparable, V any](m *map[K]V) int {
	if m == nil {
		return 0
	}
	return len(*m)
}
