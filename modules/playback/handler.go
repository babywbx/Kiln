package playback

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/babywbx/kiln/modules/accesstoken"
	"github.com/babywbx/kiln/modules/apperr"
	"github.com/babywbx/kiln/modules/config"
	"github.com/babywbx/kiln/modules/egress"
	"github.com/babywbx/kiln/modules/filecache"
	"github.com/babywbx/kiln/modules/observe"
	"github.com/babywbx/kiln/modules/packager"
	"github.com/babywbx/kiln/modules/proxyegress"
	"github.com/babywbx/kiln/modules/pull"
	"github.com/babywbx/kiln/modules/resolver"
	"github.com/babywbx/kiln/modules/security"
	"github.com/babywbx/kiln/modules/session"
	"github.com/babywbx/kiln/modules/version"
)

const (
	llhlsWaitTimeout               = 15 * time.Second
	viewerQuery                    = "viewer"
	hotAssetConstrainedMaxItemSize = 512 << 10
	hotAssetConstrainedMaxTotal    = 4 << 20
	hotAssetConstrainedMaxEntries  = 16
	hotAssetPerfMaxItemSize        = 4 << 20
	hotAssetPerfMaxTotal           = 32 << 20
	hotAssetPerfMaxEntries         = 32
	rewrittenPlaylistCacheCap      = 64
	activeFrontierPageCacheWindow  = 6 * time.Second
)

var (
	hdrM3U8        = []string{"application/vnd.apple.mpegurl"}
	hdrNoStore     = []string{"no-store"}
	hdrNoCache     = []string{"no-cache"}
	hdrImmutable   = []string{"private, max-age=31536000, immutable"}
	hdrRetryAfter1 = []string{"1"}
	hdrJSONUTF8    = []string{"application/json; charset=utf-8"}
	hdrAcceptBytes = []string{"bytes"}
	unixEpochTime  = time.Unix(0, 0)

	hdrCTMP2T  = []string{"video/mp2t"}
	hdrCTMP4   = []string{"video/mp4"}
	hdrCTAAC   = []string{"audio/aac"}
	hdrCTVTT   = []string{"text/vtt"}
	hdrCTOctet = []string{"application/octet-stream"}

	copyBufPool = sync.Pool{
		New: func() any {
			b := make([]byte, 32<<10)
			return &b
		},
	}
	smallCopyBufPool = sync.Pool{
		New: func() any {
			b := make([]byte, 4<<10)
			return &b
		},
	}
)

type pooledMAC struct {
	mac hash.Hash
	buf []byte
	sum [sha256.Size]byte
}

type Catalog interface {
	Get(string) (config.Channel, bool)
}

type Deps struct {
	Cfg       config.File
	Catalog   Catalog
	Sessions  *session.Manager
	Observe   *observe.Service
	Egress    *proxyegress.Router
	Log       *slog.Logger
	Allowed   map[string]struct{}
	Authorize func(*http.Request, string) error
	Token     func(*http.Request) string
}

type hotAssetEntry struct {
	path          string
	modTime       time.Time
	modNano       int64
	data          []byte
	contentLength []string
	lastModified  []string
}

type hotAssetFlight struct {
	done  chan struct{}
	entry *hotAssetEntry
}

type hotAssetCache struct {
	mu          sync.RWMutex
	byPath      map[string]*hotAssetEntry
	ring        []*hotAssetEntry
	next        int
	bytesIn     int
	maxItemSize int64
	maxTotal    int

	flightMu sync.Mutex
	flights  map[string]*hotAssetFlight
}

func (c *hotAssetCache) init(constrained bool) {
	if constrained {
		c.maxItemSize = hotAssetConstrainedMaxItemSize
		c.maxTotal = hotAssetConstrainedMaxTotal
		c.ring = make([]*hotAssetEntry, hotAssetConstrainedMaxEntries)
		c.byPath = make(map[string]*hotAssetEntry, hotAssetConstrainedMaxEntries)
	} else {
		c.maxItemSize = hotAssetPerfMaxItemSize
		c.maxTotal = hotAssetPerfMaxTotal
		c.ring = make([]*hotAssetEntry, hotAssetPerfMaxEntries)
		c.byPath = make(map[string]*hotAssetEntry, hotAssetPerfMaxEntries)
	}
	c.flights = make(map[string]*hotAssetFlight, 8)
}

func (c *hotAssetCache) ensureInitLocked() {
	if len(c.ring) == 0 {
		c.maxItemSize = hotAssetPerfMaxItemSize
		c.maxTotal = hotAssetPerfMaxTotal
		c.ring = make([]*hotAssetEntry, hotAssetPerfMaxEntries)
		c.byPath = make(map[string]*hotAssetEntry, hotAssetPerfMaxEntries)
		c.flights = make(map[string]*hotAssetFlight, 8)
	}
}

func (c *hotAssetCache) get(path string, modTime time.Time) (*hotAssetEntry, bool) {
	modNano := modTime.UnixNano()
	c.mu.RLock()
	entry := c.byPath[path]
	c.mu.RUnlock()
	if entry == nil || entry.modNano != modNano {
		return nil, false
	}
	return entry, true
}

func (c *hotAssetCache) getOrLoad(path string, modTime time.Time) (*hotAssetEntry, bool) {
	if cached, ok := c.get(path, modTime); ok {
		return cached, true
	}
	c.flightMu.Lock()
	if c.flights == nil {
		c.flights = make(map[string]*hotAssetFlight, 8)
	}
	if inflight, busy := c.flights[path]; busy {
		c.flightMu.Unlock()
		<-inflight.done
		if inflight.entry != nil && inflight.entry.modNano == modTime.UnixNano() {
			return inflight.entry, true
		}
		return nil, false
	}
	if cached, ok := c.get(path, modTime); ok {
		c.flightMu.Unlock()
		return cached, true
	}
	flight := &hotAssetFlight{done: make(chan struct{})}
	c.flights[path] = flight
	c.flightMu.Unlock()

	maxItem := c.maxItemSize
	if maxItem <= 0 {
		maxItem = hotAssetPerfMaxItemSize
	}
	var loaded *hotAssetEntry
	if file, err := os.Open(path); err == nil {
		if stat, sErr := file.Stat(); sErr == nil && !stat.IsDir() && stat.Size() >= 0 && stat.Size() <= maxItem {
			data := make([]byte, int(stat.Size()))
			if _, rErr := io.ReadFull(file, data); rErr == nil {
				var lastMod []string
				if !modTime.IsZero() && !modTime.Equal(unixEpochTime) {
					lastMod = []string{modTime.UTC().Format(http.TimeFormat)}
				}
				loaded = &hotAssetEntry{
					path:          path,
					modTime:       modTime,
					modNano:       modTime.UnixNano(),
					data:          data,
					contentLength: []string{strconv.Itoa(len(data))},
					lastModified:  lastMod,
				}
				c.put(loaded)
			}
		}
		_ = file.Close()
	}

	flight.entry = loaded
	close(flight.done)

	c.flightMu.Lock()
	delete(c.flights, path)
	c.flightMu.Unlock()

	return loaded, loaded != nil
}

func (c *hotAssetCache) put(entry *hotAssetEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitLocked()
	ringLen := len(c.ring)
	if prev := c.byPath[entry.path]; prev != nil {
		if prev.modNano == entry.modNano {
			return
		}
		c.bytesIn -= len(prev.data)
		delete(c.byPath, entry.path)
		for idx := range c.ring {
			if c.ring[idx] == prev {
				c.ring[idx] = nil
				break
			}
		}
	}
	for steps := 0; steps < ringLen && (c.ring[c.next] != nil || c.bytesIn+len(entry.data) > c.maxTotal); steps++ {
		if victim := c.ring[c.next]; victim != nil {
			delete(c.byPath, victim.path)
			c.bytesIn -= len(victim.data)
			c.ring[c.next] = nil
		}
		if c.bytesIn+len(entry.data) <= c.maxTotal && c.ring[c.next] == nil {
			break
		}
		c.next = (c.next + 1) % ringLen
	}
	if c.bytesIn+len(entry.data) > c.maxTotal {
		for idx := range c.ring {
			if victim := c.ring[idx]; victim != nil {
				delete(c.byPath, victim.path)
				c.bytesIn -= len(victim.data)
				c.ring[idx] = nil
				if c.bytesIn+len(entry.data) <= c.maxTotal {
					c.next = idx
					break
				}
			}
		}
	}
	if victim := c.ring[c.next]; victim != nil {
		delete(c.byPath, victim.path)
		c.bytesIn -= len(victim.data)
	}
	c.ring[c.next] = entry
	c.byPath[entry.path] = entry
	c.bytesIn += len(entry.data)
	c.next = (c.next + 1) % ringLen
}

type playlistCacheKey struct {
	channelID  string
	pathToken  string
	token      string
	generation string
	viewer     string
	bodyLen    int
	digest     uint64
}

type rewrittenPlaylistEntry struct {
	key       playlistCacheKey
	src       []byte
	rewritten []byte
}

type rewrittenPlaylistCache struct {
	mu    sync.RWMutex
	byKey map[playlistCacheKey]*rewrittenPlaylistEntry
	ring  [rewrittenPlaylistCacheCap]*rewrittenPlaylistEntry
	next  int
}

func quickBytesDigest(b []byte) uint64 {
	const offset64 = 14695981039346656037
	const prime64 = 1099511628211
	h := uint64(offset64) ^ uint64(len(b))
	n := len(b)
	if n <= 128 {
		for i := 0; i < n; i++ {
			h ^= uint64(b[i])
			h *= prime64
		}
		return h
	}
	for i := 0; i < 64; i++ {
		h ^= uint64(b[i])
		h *= prime64
	}
	for i := n - 64; i < n; i++ {
		h ^= uint64(b[i])
		h *= prime64
	}
	return h
}

func (c *rewrittenPlaylistCache) get(key playlistCacheKey, body []byte) ([]byte, bool) {
	c.mu.RLock()
	entry := c.byKey[key]
	c.mu.RUnlock()
	if entry == nil || !bytes.Equal(entry.src, body) {
		return nil, false
	}
	return entry.rewritten, true
}

func (c *rewrittenPlaylistCache) put(key playlistCacheKey, body, rewritten []byte) {
	if len(body) > 256<<10 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byKey == nil {
		c.byKey = make(map[playlistCacheKey]*rewrittenPlaylistEntry, rewrittenPlaylistCacheCap)
	}
	if prev := c.byKey[key]; prev != nil && bytes.Equal(prev.src, body) {
		return
	}
	if victim := c.ring[c.next]; victim != nil {
		delete(c.byKey, victim.key)
	}
	entry := &rewrittenPlaylistEntry{
		key:       key,
		src:       body,
		rewritten: rewritten,
	}
	c.ring[c.next] = entry
	c.byKey[key] = entry
	c.next = (c.next + 1) % rewrittenPlaylistCacheCap
}

type Handler struct {
	deps               Deps
	allowedPrivate     map[string]struct{}
	signKey            [sha256.Size]byte
	macPool            sync.Pool
	hotAssets          hotAssetCache
	rewrittenPlaylists rewrittenPlaylistCache
}

func New(deps Deps) *Handler {
	if deps.Observe == nil {
		deps.Observe = observe.New()
	}
	if deps.Log == nil {
		deps.Log = slog.Default()
	}
	if deps.Authorize == nil {
		deps.Authorize = func(*http.Request, string) error { return nil }
	}
	if deps.Token == nil {
		deps.Token = func(*http.Request) string { return "" }
	}
	handler := &Handler{
		deps:           deps,
		allowedPrivate: deps.Cfg.ExplicitAllowedHostSet(),
	}
	constrained := filecache.Enabled() || strings.EqualFold(strings.TrimSpace(deps.Cfg.Server.ResourceMode), "constrained")
	handler.hotAssets.init(constrained)
	if _, err := rand.Read(handler.signKey[:]); err != nil {
		panic("generate playback signing key: " + err.Error())
	}
	handler.macPool.New = func() any {
		return &pooledMAC{
			mac: hmac.New(sha256.New, handler.signKey[:]),
			buf: make([]byte, 0, 256),
		}
	}
	return handler
}

func (h *Handler) HandleIndex(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if r.PathValue("token") == "" {
		if err := h.deps.Authorize(r, id); err != nil {
			writeAppError(w, err)
			return
		}
	}
	var (
		active    *session.Session
		channel   config.Channel
		sourceURL string
		mode      string
		viewerID  string
	)
	if existing, ok := h.deps.Sessions.Get(id); ok {
		channel, sourceURL, _, mode = existing.SourceSnapshot()
		if channel.MaxViewers > 0 {
			var leaseOK bool
			viewerID, leaseOK = h.ensureViewerLeaseForChannel(w, r, id, channel.MaxViewers)
			if !leaseOK {
				return
			}
		}
		h.deps.Sessions.TouchSession(existing)
		active = existing
	} else {
		var leaseOK bool
		viewerID, leaseOK = h.ensureViewerLease(w, r, id)
		if !leaseOK {
			return
		}
		var err error
		active, err = h.deps.Sessions.Acquire(id)
		if err != nil {
			h.deps.Observe.IncError()
			h.deps.Log.Warn("playback acquire failed", "channel", id, "err", err)
			writeAppError(w, err)
			return
		}
		channel, sourceURL, _, mode = active.SourceSnapshot()
	}
	switch mode {
	case "hls":
		h.serveHLSIndex(w, r, channel, sourceURL, viewerID)
	case "dash":
		h.serveDASHIndex(w, r, active, channel, viewerID)
	default:
		writeAppError(w, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, "unsupported ingress"))
	}
}

func (h *Handler) serveHLSIndex(w http.ResponseWriter, r *http.Request, channel config.Channel, sourceURL, viewerID string) {
	resolved, err := h.deps.Sessions.ResolveChannelSource(r.Context(), channel, sourceURL, resolver.ReasonStartup, false)
	if err != nil {
		h.deps.Observe.IncError()
		writeAppError(w, err)
		return
	}
	body, finalURL, err := h.deps.Sessions.Pull().GetBytes(r.Context(), pull.Request{
		URL:                      mergeHLSDeliveryDirectivesRaw(resolved.SourceURL, r.URL.RawQuery),
		UserAgent:                version.UserAgent(resolved.UserAgent),
		Headers:                  resolved.Headers,
		HeaderOrigin:             resolved.SourceURL,
		ChannelID:                channel.ID,
		UpgradeInsecureRedirects: h.deps.Cfg.UpgradeInsecureRedirectsFor(channel),
	})
	if err != nil && apperr.IsAuthRejected(err) && h.deps.Sessions.HasSourceResolver(channel) {
		if refreshed, rErr := h.deps.Sessions.ResolveChannelSource(r.Context(), channel, sourceURL, resolver.ReasonAuthRejected, true); rErr == nil {
			resolved = refreshed
			body, finalURL, err = h.deps.Sessions.Pull().GetBytes(r.Context(), pull.Request{
				URL:                      mergeHLSDeliveryDirectivesRaw(resolved.SourceURL, r.URL.RawQuery),
				UserAgent:                version.UserAgent(resolved.UserAgent),
				Headers:                  resolved.Headers,
				HeaderOrigin:             resolved.SourceURL,
				ChannelID:                channel.ID,
				UpgradeInsecureRedirects: h.deps.Cfg.UpgradeInsecureRedirectsFor(channel),
			})
		}
	}
	if err != nil {
		h.deps.Observe.IncError()
		writeAppError(w, err)
		return
	}
	prefix := "/v1/play/" + channel.ID + "/u/"
	token := ""
	if pathToken := r.PathValue("token"); pathToken != "" && accesstoken.Valid(pathToken) {
		prefix = "/p/" + pathToken + "/play/" + channel.ID + "/u/"
	} else {
		token = h.deps.Token(r)
	}
	var qbuf [256]byte
	querySuffix := formatUpstreamQuerySuffix(&qbuf, token, rawQueryGet(r.URL.RawQuery, viewerQuery))
	rewritten, err := egress.RewritePlaylistBytesAppend(
		body, finalURL, prefix, querySuffix, h.deps.Allowed, h.shouldRewriteChannel(channel),
		h.appendUpstreamSignature(channel.ID),
	)
	if err != nil {
		h.deps.Observe.IncError()
		writeAppError(w, apperr.Wrap(apperr.CodeUpstream, http.StatusBadGateway, "invalid upstream playlist", err))
		return
	}
	if channel.MaxViewers > 0 && !h.admitViewer(w, channel.ID, viewerID) {
		return
	}
	h.deps.Observe.AddBytesOut(int64(len(rewritten)))
	hdr := w.Header()
	hdr["Content-Type"] = hdrM3U8
	hdr["Cache-Control"] = hdrNoStore
	_, _ = w.Write(rewritten)
}

func (h *Handler) shouldRewrite(channelID string) egress.RewriteDecision {
	channel, _ := h.deps.Catalog.Get(channelID)
	channel.ID = channelID
	return h.shouldRewriteChannel(channel)
}

func (h *Handler) shouldRewriteChannel(channel config.Channel) egress.RewriteDecision {
	requiresUpstreamConfiguration := strings.TrimSpace(channel.UserAgent) != "" || h.deps.Sessions.HasSourceResolver(channel)
	if !requiresUpstreamConfiguration {
		for name, value := range h.deps.Sessions.HeadersFor(channel) {
			if strings.TrimSpace(name) != "" && strings.TrimSpace(value) != "" {
				requiresUpstreamConfiguration = true
				break
			}
		}
	}
	forceAutoProxy := h.deps.Egress != nil &&
		h.deps.Egress.Config().PlaylistPolicy == proxyegress.PolicyAuto &&
		requiresUpstreamConfiguration
	channelID := channel.ID
	maxViewers := channel.MaxViewers
	return func(absolute string) bool {
		return maxViewers > 0 ||
			forceAutoProxy ||
			h.deps.Egress == nil ||
			h.deps.Egress.ShouldRewriteURL(absolute, channelID)
	}
}

func (h *Handler) serveDASHIndex(w http.ResponseWriter, r *http.Request, active *session.Session, channel config.Channel, viewerID string) {
	publication, generation := active.PublicationSnapshot()
	if publication == nil {
		h.deps.Observe.IncError()
		writeAppError(w, apperr.New(apperr.CodeNotReady, http.StatusBadGateway, "playlist not ready"))
		return
	}
	body, ok := publication.Playlist(publication.Master())
	if !ok {
		h.deps.Observe.IncError()
		writeAppError(w, apperr.New(apperr.CodeNotReady, http.StatusBadGateway, "playlist not ready"))
		return
	}
	if channel.MaxViewers > 0 && !h.admitViewer(w, channel.ID, viewerID) {
		return
	}
	h.writePlaylist(w, r, channel.ID, body, generation)
}

func (h *Handler) writePlaylist(w http.ResponseWriter, r *http.Request, channelID string, body []byte, generation string) {
	rawPathToken := r.PathValue("token")
	effPathToken := ""
	token := ""
	if rawPathToken != "" {
		if accesstoken.Valid(rawPathToken) {
			effPathToken = rawPathToken
		} else {
			token = h.deps.Token(r)
		}
	} else {
		token = h.deps.Token(r)
	}
	viewer := rawQueryGet(r.URL.RawQuery, viewerQuery)
	cacheKey := playlistCacheKey{
		channelID:  channelID,
		pathToken:  effPathToken,
		token:      token,
		generation: generation,
		viewer:     viewer,
		bodyLen:    len(body),
		digest:     quickBytesDigest(body),
	}
	out, ok := h.rewrittenPlaylists.get(cacheKey, body)
	if !ok {
		prefix := "/v1/play/" + channelID + "/live/"
		if effPathToken != "" {
			prefix = "/p/" + effPathToken + "/play/" + channelID + "/live/"
		}
		out = rewriteLocalPlaylistWithQuery(body, prefix, token, generation, viewer)
		h.rewrittenPlaylists.put(cacheKey, body, out)
	}
	h.deps.Observe.AddBytesOut(int64(len(out)))
	hdr := w.Header()
	hdr["Content-Type"] = hdrM3U8
	hdr["Cache-Control"] = hdrNoStore
	_, _ = w.Write(out)
}

func (h *Handler) HandleLiveFile(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	fileName := path.Base(r.PathValue("file"))
	if !safeFileName(fileName) {
		writeAppError(w, apperr.ErrNotFound)
		return
	}
	if r.PathValue("token") == "" {
		if err := h.deps.Authorize(r, id); err != nil {
			writeAppError(w, err)
			return
		}
	}
	active, ok := h.deps.Sessions.Get(id)
	if !ok {
		if !h.refreshViewer(w, r, id) {
			return
		}
		writeAppError(w, apperr.New(apperr.CodeNotFound, http.StatusGone, "session is not running"))
		return
	}
	publication, generation, maxViewers := active.LiveSnapshot()
	if maxViewers > 0 {
		if !h.refreshViewerLease(w, r, id) {
			return
		}
	}
	requested := rawQueryGet(r.URL.RawQuery, "g")
	isPlaylist := strings.HasSuffix(fileName, ".m3u8")
	if generation != "" && (requested == "" || requested != generation && isPlaylist) {
		redirectWithQuery(w, r, "g", generation)
		return
	}
	if requested != "" && requested != generation {
		w.Header()["Retry-After"] = hdrRetryAfter1
		writeAppError(w, apperr.New(apperr.CodeNotFound, http.StatusGone, "publication generation is gone"))
		return
	}
	h.deps.Sessions.TouchSession(active)
	if publication == nil {
		writeAppError(w, apperr.ErrNotFound)
		return
	}
	if isPlaylist {
		body, found, err := playlistForRequest(r, publication, fileName)
		if err != nil {
			writeAppError(w, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, err.Error()))
			return
		}
		if !found {
			writeAppError(w, apperr.ErrNotFound)
			return
		}
		h.writePlaylist(w, r, id, body, generation)
		return
	}
	asset, found := publication.Asset(fileName)
	if !found {
		if contextual, supportsContext := publication.(packager.ContextPublication); supportsContext {
			var err error
			waitContext, cancel := context.WithTimeout(r.Context(), llhlsWaitTimeout)
			asset, found, err = contextual.AssetContext(waitContext, fileName)
			cancel()
			if err != nil {
				if r.Context().Err() != nil || errors.Is(err, context.Canceled) {
					return
				}
				if errors.Is(err, context.DeadlineExceeded) {
					h.deps.Observe.IncError()
					w.Header()["Retry-After"] = hdrRetryAfter1
					writeAppError(w, apperr.New(apperr.CodeUnavailable, http.StatusServiceUnavailable, "media part not ready"))
					return
				}
				writeAppError(w, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, err.Error()))
				return
			}
		}
	}
	if !found {
		writeAppError(w, apperr.ErrNotFound)
		return
	}
	if asset.Immutable && !filecache.Enabled() {
		if cached, ok := h.hotAssets.getOrLoad(asset.Path, asset.ModTime); ok {
			h.serveCachedAsset(w, r, fileName, cached)
			return
		}
	}
	file, err := os.Open(asset.Path)
	if err != nil {
		writeAppError(w, apperr.ErrNotFound)
		return
	}
	defer file.Close()
	stat, err := file.Stat()
	if err != nil || stat.IsDir() {
		writeAppError(w, apperr.ErrNotFound)
		return
	}
	hdr := w.Header()
	hdr["Content-Type"] = contentTypeHeaderFor(fileName)
	delete(hdr, "Pragma")
	if asset.Immutable {
		hdr["Cache-Control"] = hdrImmutable
	} else {
		hdr["Cache-Control"] = hdrNoCache
	}
	counter := &bodyCountWriter{ResponseWriter: w}
	http.ServeContent(counter, r, fileName, asset.ModTime, file)
	if !asset.Immutable || asset.ModTime.IsZero() || time.Since(asset.ModTime) > activeFrontierPageCacheWindow {
		filecache.DropAfterRead(file)
	}
	h.deps.Observe.AddBytesOut(counter.written)
}

func (h *Handler) serveCachedAsset(w http.ResponseWriter, r *http.Request, fileName string, entry *hotAssetEntry) {
	hdr := w.Header()
	hdr["Content-Type"] = contentTypeHeaderFor(fileName)
	delete(hdr, "Pragma")
	hdr["Cache-Control"] = hdrImmutable
	if r.Method == http.MethodGet &&
		len(r.Header["Range"]) == 0 &&
		len(r.Header["If-Modified-Since"]) == 0 &&
		len(r.Header["If-Unmodified-Since"]) == 0 &&
		len(r.Header["If-None-Match"]) == 0 &&
		len(r.Header["If-Match"]) == 0 {
		hdr["Accept-Ranges"] = hdrAcceptBytes
		hdr["Content-Length"] = entry.contentLength
		if entry.lastModified != nil {
			hdr["Last-Modified"] = entry.lastModified
		}
		written, _ := w.Write(entry.data)
		h.deps.Observe.AddBytesOut(int64(written))
		return
	}
	counter := &bodyCountWriter{ResponseWriter: w}
	http.ServeContent(counter, r, fileName, entry.modTime, bytes.NewReader(entry.data))
	h.deps.Observe.AddBytesOut(counter.written)
}

func (h *Handler) HandleUpstream(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	absolute, err := egress.DecodeUpstream(r.PathValue("upstream"))
	if err != nil {
		writeAppError(w, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, "bad upstream"))
		return
	}
	if !h.validUpstreamSignature(id, absolute, rawQueryGet(r.URL.RawQuery, "sig")) {
		writeAppError(w, apperr.New(apperr.CodeForbidden, http.StatusForbidden, "invalid upstream signature"))
		return
	}
	if err := security.MediaHostOK(absolute, h.allowedPrivate); err != nil {
		writeAppError(w, apperr.New(apperr.CodeForbidden, http.StatusForbidden, "upstream host not allowed"))
		return
	}
	absolute = mergeHLSDeliveryDirectivesRaw(absolute, r.URL.RawQuery)
	if r.PathValue("token") == "" {
		if err := h.deps.Authorize(r, id); err != nil {
			writeAppError(w, err)
			return
		}
	}
	channel, ok := h.deps.Catalog.Get(id)
	if !ok {
		writeAppError(w, session.ErrNotFound)
		return
	}
	if channel.MaxViewers > 0 && !h.refreshViewerLease(w, r, id) {
		return
	}
	active, err := h.deps.Sessions.Acquire(id)
	if err != nil {
		writeAppError(w, err)
		return
	}
	_, sourceURL, _, _ := active.SourceSnapshot()
	resolved, err := h.deps.Sessions.ResolveChannelSource(r.Context(), channel, sourceURL, resolver.ReasonStartup, false)
	if err != nil {
		h.deps.Observe.IncError()
		writeAppError(w, err)
		return
	}
	var forwardHeaders http.Header
	for _, name := range [...]string{"Range", "If-Range"} {
		values := r.Header.Values(name)
		if len(values) == 0 {
			continue
		}
		if forwardHeaders == nil {
			forwardHeaders = make(http.Header, 2)
		}
		for _, value := range values {
			forwardHeaders.Add(name, value)
		}
	}
	response, err := h.deps.Sessions.Pull().Get(r.Context(), pull.Request{
		URL: absolute, UserAgent: version.UserAgent(resolved.UserAgent),
		Headers: resolved.Headers, HeaderOrigin: resolved.SourceURL, ChannelID: id,
		ForwardHeaders:           forwardHeaders,
		PreserveMediaErrors:      true,
		UpgradeInsecureRedirects: h.deps.Cfg.UpgradeInsecureRedirectsFor(channel),
	})
	if err != nil && apperr.IsAuthRejected(err) && h.deps.Sessions.HasSourceResolver(channel) {
		if refreshed, rErr := h.deps.Sessions.ResolveChannelSource(r.Context(), channel, sourceURL, resolver.ReasonAuthRejected, true); rErr == nil {
			resolved = refreshed
			response, err = h.deps.Sessions.Pull().Get(r.Context(), pull.Request{
				URL: absolute, UserAgent: version.UserAgent(resolved.UserAgent),
				Headers: resolved.Headers, HeaderOrigin: resolved.SourceURL, ChannelID: id,
				ForwardHeaders:           forwardHeaders,
				PreserveMediaErrors:      true,
				UpgradeInsecureRedirects: h.deps.Cfg.UpgradeInsecureRedirectsFor(channel),
			})
		}
	}
	if err != nil {
		if strings.Contains(err.Error(), "probe target") {
			writeAppError(w, apperr.New(apperr.CodeForbidden, http.StatusForbidden, "upstream host not allowed"))
			return
		}
		h.deps.Observe.IncError()
		code, status, _ := apperr.PublicMessage(err)
		writeAppError(w, apperr.New(code, status, "upstream request failed"))
		return
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusGone ||
		response.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		h.deps.Observe.IncError()
		w.Header()["Cache-Control"] = hdrNoCache
		if response.StatusCode == http.StatusRequestedRangeNotSatisfiable {
			if contentRange := response.Header.Get("Content-Range"); contentRange != "" {
				w.Header().Set("Content-Range", contentRange)
			}
		}
		w.WriteHeader(response.StatusCode)
		return
	}
	contentType := response.ContentType
	if contentType == "" {
		contentType = contentTypeFor(absolute)
	}
	basePath := absolute
	if q := strings.IndexByte(basePath, '?'); q >= 0 {
		basePath = basePath[:q]
	}
	if strings.Contains(contentType, "mpegurl") || strings.HasSuffix(basePath, ".m3u8") {
		maxPlaylistBytes := h.deps.Cfg.Security.MaxPlaylistBytes
		if maxPlaylistBytes <= 0 {
			maxPlaylistBytes = 8 << 20
		}
		body, err := io.ReadAll(io.LimitReader(response.Body, maxPlaylistBytes+1))
		if err != nil {
			writeAppError(w, apperr.Wrap(apperr.CodeUpstream, http.StatusBadGateway, "read playlist failed", err))
			return
		}
		if int64(len(body)) > maxPlaylistBytes {
			writeAppError(w, apperr.New(apperr.CodeUpstream, http.StatusBadGateway, "playlist too large"))
			return
		}
		prefix := "/v1/play/" + id + "/u/"
		token := ""
		if pathToken := r.PathValue("token"); pathToken != "" && accesstoken.Valid(pathToken) {
			prefix = "/p/" + pathToken + "/play/" + id + "/u/"
		} else {
			token = h.deps.Token(r)
		}
		var qbuf [256]byte
		querySuffix := formatUpstreamQuerySuffix(&qbuf, token, rawQueryGet(r.URL.RawQuery, viewerQuery))
		out, err := egress.RewritePlaylistBytesAppend(
			body, response.FinalURL, prefix, querySuffix, h.deps.Allowed, h.shouldRewriteChannel(channel),
			h.appendUpstreamSignature(id),
		)
		if err != nil {
			writeAppError(w, apperr.Wrap(apperr.CodeUpstream, http.StatusBadGateway, "invalid upstream playlist", err))
			return
		}
		h.deps.Observe.AddBytesOut(int64(len(out)))
		hdr := w.Header()
		hdr["Content-Type"] = hdrM3U8
		hdr["Cache-Control"] = hdrNoStore
		_, _ = w.Write(out)
		return
	}
	hdr := w.Header()
	hdr.Set("Content-Type", contentType)
	hdr["Cache-Control"] = hdrNoCache
	responseHeaderNames := [...]string{"Content-Range", "Accept-Ranges", "Content-Length", "ETag", "Last-Modified"}
	for _, name := range responseHeaderNames {
		for _, value := range response.Header.Values(name) {
			hdr.Add(name, value)
		}
	}
	if hdr.Get("Content-Length") == "" && response.ContentLength >= 0 {
		hdr.Set("Content-Length", strconv.FormatInt(response.ContentLength, 10))
	}
	stream := &commitTrackingWriter{ResponseWriter: w, statusCode: response.StatusCode}
	bufp := copyBufPool.Get().(*[]byte)
	written, copyErr := io.CopyBuffer(stream, response.Body, *bufp)
	copyBufPool.Put(bufp)
	h.deps.Observe.AddBytesOut(written)
	if copyErr != nil {
		h.deps.Observe.IncError()
		h.deps.Log.Warn("stream upstream body failed", "channel", id, "err", copyErr)
		if !stream.committed {
			for _, name := range responseHeaderNames {
				hdr.Del(name)
			}
			writeAppError(w, apperr.Wrap(apperr.CodeUpstream, http.StatusBadGateway, "read upstream body failed", copyErr))
			return
		}
		panic(http.ErrAbortHandler)
	}
	if !stream.committed {
		w.WriteHeader(response.StatusCode)
		stream.committed = true
	}
}

func (h *Handler) ensureViewerLease(w http.ResponseWriter, r *http.Request, channelID string) (string, bool) {
	channel, ok := h.deps.Catalog.Get(channelID)
	if !ok {
		writeAppError(w, session.ErrNotFound)
		return "", false
	}
	return h.ensureViewerLeaseForChannel(w, r, channelID, channel.MaxViewers)
}

func (h *Handler) ensureViewerLeaseForChannel(w http.ResponseWriter, r *http.Request, channelID string, maxViewers int) (string, bool) {
	if maxViewers <= 0 {
		return "", true
	}
	if viewerID, ok := h.viewerID(channelID, rawQueryGet(r.URL.RawQuery, viewerQuery)); ok {
		return viewerID, true
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		writeAppError(w, apperr.Internal(err))
		return "", false
	}
	viewerID := hex.EncodeToString(nonce[:])
	lease := viewerID + "." + h.viewerSignature(channelID, viewerID)
	redirectWithQuery(w, r, viewerQuery, lease)
	return "", false
}

func (h *Handler) admitViewer(w http.ResponseWriter, channelID, viewerID string) bool {
	if err := h.deps.Sessions.AdmitViewer(channelID, viewerID); err != nil {
		writeAppError(w, err)
		return false
	}
	return true
}

func (h *Handler) refreshViewer(w http.ResponseWriter, r *http.Request, channelID string) bool {
	channel, ok := h.deps.Catalog.Get(channelID)
	if !ok {
		writeAppError(w, session.ErrNotFound)
		return false
	}
	if channel.MaxViewers <= 0 {
		return true
	}
	return h.refreshViewerLease(w, r, channelID)
}

func (h *Handler) refreshViewerLease(w http.ResponseWriter, r *http.Request, channelID string) bool {
	viewerID, ok := h.viewerID(channelID, rawQueryGet(r.URL.RawQuery, viewerQuery))
	if !ok {
		writeAppError(w, apperr.New(apperr.CodeForbidden, http.StatusForbidden, "invalid viewer lease"))
		return false
	}
	if err := h.deps.Sessions.RefreshViewer(channelID, viewerID); err != nil {
		writeAppError(w, err)
		return false
	}
	return true
}

func decodeHex16(s string) bool {
	if len(s) != 32 {
		return false
	}
	var raw [32]byte
	var dst [16]byte
	copy(raw[:], s)
	_, err := hex.Decode(dst[:], raw[:])
	return err == nil
}

func decodeHex32(s string) ([sha256.Size]byte, bool) {
	var dst [sha256.Size]byte
	if len(s) != sha256.Size*2 {
		return dst, false
	}
	var raw [sha256.Size * 2]byte
	copy(raw[:], s)
	if _, err := hex.Decode(dst[:], raw[:]); err != nil {
		return dst, false
	}
	return dst, true
}

func (h *Handler) computeMAC(namespace, channelID, value string) [sha256.Size]byte {
	pm := h.macPool.Get().(*pooledMAC)
	pm.mac.Reset()
	pm.buf = append(pm.buf[:0], namespace...)
	pm.buf = append(pm.buf, 0)
	pm.buf = append(pm.buf, channelID...)
	pm.buf = append(pm.buf, 0)
	pm.buf = append(pm.buf, value...)
	_, _ = pm.mac.Write(pm.buf)
	_ = pm.mac.Sum(pm.sum[:0])
	sum := pm.sum
	if cap(pm.buf) <= 4096 {
		h.macPool.Put(pm)
	}
	return sum
}

func (h *Handler) viewerID(channelID, lease string) (string, bool) {
	viewerID, encoded, ok := strings.Cut(lease, ".")
	if !ok || !decodeHex16(viewerID) {
		return "", false
	}
	signature, ok := decodeHex32(encoded)
	if !ok {
		return "", false
	}
	expected := h.computeMAC("viewer", channelID, viewerID)
	return viewerID, hmac.Equal(signature[:], expected[:])
}

func (h *Handler) viewerSignature(channelID, viewerID string) string {
	return h.signature("viewer", channelID, viewerID)
}

func (h *Handler) upstreamSignature(channelID, absolute string) string {
	return h.signature("upstream", channelID, absolute)
}

func (h *Handler) signature(namespace, channelID, value string) string {
	sum := h.computeMAC(namespace, channelID, value)
	return hex.EncodeToString(sum[:])
}

func (h *Handler) signUpstream(channelID string) egress.UpstreamSigner {
	return func(absolute string) string {
		return h.upstreamSignature(channelID, absolute)
	}
}

func (h *Handler) appendUpstreamSignature(channelID string) egress.UpstreamSignerAppend {
	return func(dst []byte, absolute string) []byte {
		sum := h.computeMAC("upstream", channelID, absolute)
		return hex.AppendEncode(dst, sum[:])
	}
}

func (h *Handler) validUpstreamSignature(channelID, absolute, encoded string) bool {
	signature, ok := decodeHex32(encoded)
	if !ok {
		return false
	}
	expected := h.computeMAC("upstream", channelID, absolute)
	return hmac.Equal(signature[:], expected[:])
}

func needsQueryEscape(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			continue
		}
		return true
	}
	return false
}

func appendQueryEscaped(dst []byte, s string) []byte {
	if !needsQueryEscape(s) {
		return append(dst, s...)
	}
	return append(dst, url.QueryEscape(s)...)
}

func isSafeBaseAssetName(name []byte) bool {
	if len(name) == 0 || (len(name) == 1 && name[0] == '.') {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c == '/' || c == '\\' {
			return false
		}
		if c == '.' && i+1 < len(name) && name[i+1] == '.' {
			return false
		}
	}
	return true
}

func RewriteLocalPlaylist(body []byte, prefix, token, generation string) []byte {
	return rewriteLocalPlaylistWithQuery(body, prefix, token, generation, "")
}

func rewriteLocalPlaylistWithQuery(body []byte, prefix, token, generation, viewer string) []byte {
	var qbuf [256]byte
	qs := qbuf[:0]
	if generation != "" {
		qs = append(qs, "?g="...)
		qs = appendQueryEscaped(qs, generation)
	}
	if token != "" && !strings.HasPrefix(prefix, "/p/") {
		if len(qs) == 0 {
			qs = append(qs, "?token="...)
		} else {
			qs = append(qs, "&token="...)
		}
		qs = appendQueryEscaped(qs, token)
	}
	if viewer != "" {
		if len(qs) == 0 {
			qs = append(qs, "?viewer="...)
		} else {
			qs = append(qs, "&viewer="...)
		}
		qs = appendQueryEscaped(qs, viewer)
	}

	lineCount := bytes.Count(body, []byte{'\n'}) + 1
	out := make([]byte, 0, len(body)+lineCount*(len(prefix)+len(qs)))
	rest := body
	firstLine := true
	for {
		line, after, hasNL := bytes.Cut(rest, []byte{'\n'})
		if !firstLine {
			out = append(out, '\n')
		}
		firstLine = false
		trimmed := bytes.TrimSpace(line)
		switch {
		case len(trimmed) == 0:
			out = append(out, line...)
		case trimmed[0] == '#':
			out = appendRewrittenTagURI(out, line, prefix, qs, viewer)
		default:
			out = appendLocalURL(out, trimmed, prefix, qs, viewer)
		}
		if !hasNL {
			break
		}
		rest = after
	}
	return out
}

func appendRewrittenTagURI(out, line []byte, prefix string, qs []byte, viewer string) []byte {
	const key = `URI="`
	index := bytes.Index(line, []byte(key))
	if index < 0 {
		return append(out, line...)
	}
	start := index + len(key)
	end := bytes.IndexByte(line[start:], '"')
	if end < 0 {
		return append(out, line...)
	}
	reference := line[start : start+end]
	if len(reference) == 0 {
		return append(out, line...)
	}
	out = append(out, line[:start]...)
	name := bytes.TrimSpace(reference)
	if isSafeBaseAssetName(name) {
		out = append(out, prefix...)
		out = append(out, name...)
		out = append(out, qs...)
	} else if viewer != "" && len(reference) > 0 && reference[0] == '/' && (len(reference) == 1 || reference[1] != '/') {
		out = append(out, appendQuery(string(reference), viewerQuery, viewer)...)
	} else {
		out = append(out, reference...)
	}
	return append(out, line[start+end:]...)
}

func appendLocalURL(out, trimmed []byte, prefix string, qs []byte, viewer string) []byte {
	if isSafeBaseAssetName(trimmed) {
		out = append(out, prefix...)
		out = append(out, trimmed...)
		return append(out, qs...)
	}
	if viewer != "" && len(trimmed) > 0 && trimmed[0] == '/' && (len(trimmed) == 1 || trimmed[1] != '/') {
		return append(out, appendQuery(string(trimmed), viewerQuery, viewer)...)
	}
	return append(out, trimmed...)
}

func rawQueryLookup(rawQuery, key string) (string, bool) {
	for rawQuery != "" {
		var part string
		part, rawQuery, _ = strings.Cut(rawQuery, "&")
		if part == "" {
			continue
		}
		k, v, _ := strings.Cut(part, "=")
		if strings.IndexByte(k, '%') >= 0 || strings.IndexByte(k, '+') >= 0 {
			var err error
			k, err = url.QueryUnescape(k)
			if err != nil {
				continue
			}
		}
		if k != key {
			continue
		}
		if strings.IndexByte(v, '%') >= 0 || strings.IndexByte(v, '+') >= 0 {
			unescaped, err := url.QueryUnescape(v)
			if err != nil {
				continue
			}
			return unescaped, true
		}
		return v, true
	}
	return "", false
}

func rawQueryGet(rawQuery, key string) string {
	v, _ := rawQueryLookup(rawQuery, key)
	return v
}

func ParseHLSPlaylistRequest(r *http.Request) (packager.PlaylistRequest, bool, error) {
	rawQuery := r.URL.RawQuery
	if !strings.Contains(rawQuery, "_HLS_") && !strings.Contains(rawQuery, "%5FHLS%5F") && !strings.Contains(rawQuery, "%5fhls%5f") {
		return packager.PlaylistRequest{}, false, nil
	}
	request := packager.PlaylistRequest{}
	lowLatency := false
	if raw, present := rawQueryLookup(rawQuery, "_HLS_skip"); present {
		lowLatency = true
		value := strings.TrimSpace(raw)
		if !strings.EqualFold(value, "YES") && !strings.EqualFold(value, "V2") {
			return request, true, fmt.Errorf("_HLS_skip must be YES or v2")
		}
		request.Skip = true
	}
	parseUint := func(key string) (*uint64, error) {
		raw, present := rawQueryLookup(rawQuery, key)
		if !present {
			return nil, nil
		}
		lowLatency = true
		if strings.TrimSpace(raw) == "" {
			return nil, fmt.Errorf("%s requires an unsigned integer", key)
		}
		value, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%s requires an unsigned integer", key)
		}
		return &value, nil
	}
	var err error
	request.MSN, err = parseUint("_HLS_msn")
	if err != nil {
		return request, lowLatency, err
	}
	request.Part, err = parseUint("_HLS_part")
	if err != nil {
		return request, lowLatency, err
	}
	if request.Part != nil && request.MSN == nil {
		return request, lowLatency, fmt.Errorf("_HLS_part requires _HLS_msn")
	}
	return request, lowLatency, nil
}

func playlistForRequest(r *http.Request, publication packager.Publication, name string) ([]byte, bool, error) {
	request, lowLatency, err := ParseHLSPlaylistRequest(r)
	if err != nil {
		return nil, false, err
	}
	contextual, supportsContext := publication.(packager.ContextPublication)
	if !lowLatency || !supportsContext {
		body, ok := publication.Playlist(name)
		return body, ok, nil
	}
	waitContext, cancel := context.WithTimeout(r.Context(), llhlsWaitTimeout)
	view, ok, err := contextual.PlaylistContext(waitContext, name, request)
	cancel()
	if errors.Is(err, context.DeadlineExceeded) && r.Context().Err() == nil {
		body, found := publication.Playlist(name)
		return body, found, nil
	}
	if err != nil {
		return nil, ok, err
	}
	return view.Body, ok, nil
}

func redirectWithQuery(w http.ResponseWriter, r *http.Request, key, value string) {
	target := r.URL.Clone()
	query := target.Query()
	query.Set(key, value)
	target.RawQuery = query.Encode()
	w.Header()["Cache-Control"] = hdrNoStore
	http.Redirect(w, r, target.String(), http.StatusTemporaryRedirect)
}

func contentTypeHeaderFor(name string) []string {
	if q := strings.IndexByte(name, '?'); q >= 0 {
		name = name[:q]
	}
	ext := path.Ext(name)
	switch {
	case strings.EqualFold(ext, ".m3u8"):
		return hdrM3U8
	case strings.EqualFold(ext, ".ts"):
		return hdrCTMP2T
	case strings.EqualFold(ext, ".m4s"), strings.EqualFold(ext, ".mp4"):
		return hdrCTMP4
	case strings.EqualFold(ext, ".aac"):
		return hdrCTAAC
	case strings.EqualFold(ext, ".vtt"):
		return hdrCTVTT
	default:
		return hdrCTOctet
	}
}

func contentTypeFor(name string) string {
	return contentTypeHeaderFor(name)[0]
}

func formatUpstreamQuerySuffix(buf *[256]byte, token, viewer string) string {
	if token == "" && viewer == "" {
		return ""
	}
	b := buf[:0]
	if token != "" {
		b = append(b, "&token="...)
		b = appendQueryEscaped(b, token)
	}
	if viewer != "" {
		b = append(b, "&viewer="...)
		b = appendQueryEscaped(b, viewer)
	}
	return string(b)
}

func appendTokenToPlaylistURLs(playlist, token string) string {
	return appendQueryToPlaylistURLs(playlist, "token", token, true)
}

func appendViewerToPlaylistURLs(playlist, viewer string) string {
	if viewer == "" {
		return playlist
	}
	return appendQueryToPlaylistURLs(playlist, viewerQuery, viewer, true)
}

func appendQueryToPlaylistURLs(playlist, key, value string, localOnly bool) string {
	var b strings.Builder
	b.Grow(len(playlist) + 64)
	for rest := playlist; ; {
		line, after, hasNL := strings.Cut(rest, "\n")
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "":
			b.WriteString(line)
		case trimmed[0] == '#':
			if strings.Contains(trimmed, `URI="`) {
				b.WriteString(injectQueryInURITag(trimmed, key, value, localOnly))
			} else {
				b.WriteString(line)
			}
		case playlistQueryTarget(trimmed, localOnly):
			b.WriteString(appendQuery(trimmed, key, value))
		default:
			b.WriteString(line)
		}
		if !hasNL {
			break
		}
		b.WriteByte('\n')
		rest = after
	}
	return b.String()
}

func injectQueryInURITag(tag, key, value string, localOnly bool) string {
	const marker = `URI="`
	index := strings.Index(tag, marker)
	if index < 0 {
		return tag
	}
	start := index + len(marker)
	end := strings.Index(tag[start:], `"`)
	if end < 0 {
		return tag
	}
	uri := tag[start : start+end]
	if playlistQueryTarget(uri, localOnly) {
		uri = appendQuery(uri, key, value)
	}
	return tag[:start] + uri + tag[start+end:]
}

func playlistQueryTarget(raw string, localOnly bool) bool {
	if strings.HasPrefix(raw, "//") {
		return false
	}
	if strings.HasPrefix(raw, "/") {
		return true
	}
	return !localOnly && (strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://"))
}

func appendQuery(raw, key, value string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		separator := "?"
		if strings.Contains(raw, "?") {
			separator = "&"
		}
		return raw + separator + key + "=" + url.QueryEscape(value)
	}
	query := parsed.Query()
	query.Set(key, value)
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

func mergeHLSDeliveryDirectivesRaw(raw, rawQuery string) string {
	if !strings.Contains(rawQuery, "_HLS_") && !strings.Contains(rawQuery, "%5FHLS%5F") && !strings.Contains(rawQuery, "%5fhls%5f") {
		return raw
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	query := parsed.Query()
	changed := false
	for _, key := range [...]string{"_HLS_msn", "_HLS_part", "_HLS_skip"} {
		if value := rawQueryGet(rawQuery, key); value != "" {
			query.Set(key, value)
			changed = true
		}
	}
	if !changed {
		return raw
	}
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

func safeFileName(name string) bool {
	return name != "" && name != "." && name != ".." &&
		!strings.Contains(name, "/") && !strings.Contains(name, "\\") && !strings.Contains(name, "..")
}

func writeAppError(w http.ResponseWriter, err error) {
	code, status, message := apperr.PublicMessage(err)
	w.Header()["Content-Type"] = hdrJSONUTF8
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{"code": string(code), "message": message},
	})
}

type writerOnly struct {
	io.Writer
}

type bodyCountWriter struct {
	http.ResponseWriter
	written int64
}

func (w *bodyCountWriter) Write(body []byte) (int, error) {
	written, err := w.ResponseWriter.Write(body)
	w.written += int64(written)
	return written, err
}

func (w *bodyCountWriter) ReadFrom(r io.Reader) (int64, error) {
	if lr, ok := r.(*io.LimitedReader); ok && lr.N <= 4<<10 {
		if lr.N <= 0 {
			return 0, nil
		}
		bufp := smallCopyBufPool.Get().(*[]byte)
		n, err := io.CopyBuffer(writerOnly{w.ResponseWriter}, r, (*bufp)[:lr.N])
		smallCopyBufPool.Put(bufp)
		w.written += n
		return n, err
	}
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		n, err := rf.ReadFrom(r)
		w.written += n
		return n, err
	}
	bufp := copyBufPool.Get().(*[]byte)
	n, err := io.CopyBuffer(writerOnly{w.ResponseWriter}, r, *bufp)
	copyBufPool.Put(bufp)
	w.written += n
	return n, err
}

func (w *bodyCountWriter) Flush() {
	if fl, ok := w.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}

func (w *bodyCountWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

type commitTrackingWriter struct {
	http.ResponseWriter
	committed  bool
	statusCode int
}

func (w *commitTrackingWriter) Write(body []byte) (int, error) {
	if !w.committed {
		w.WriteHeader(w.statusCode)
		w.committed = true
	}
	written, err := w.ResponseWriter.Write(body)
	return written, err
}
