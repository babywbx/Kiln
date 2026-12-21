package session

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/babywbx/kiln/modules/apperr"
	"github.com/babywbx/kiln/modules/config"
	"github.com/babywbx/kiln/modules/observe"
	"github.com/babywbx/kiln/modules/packager"
	"github.com/babywbx/kiln/modules/packager/mpd"
	"github.com/babywbx/kiln/modules/proxyegress"
	"github.com/babywbx/kiln/modules/pull"
	"github.com/babywbx/kiln/modules/resolver"
	"github.com/babywbx/kiln/modules/version"
)

var (
	ErrNotFound    = apperr.New(apperr.CodeNotFound, 404, "channel not found")
	ErrViewerLease = apperr.New(apperr.CodeForbidden, 403, "viewer lease expired")
	ErrViewerLimit = apperr.New(apperr.CodeTooMany, 429, "channel viewer limit reached")
)

const (
	maxDashRestarts     = 8
	restartBaseDelay    = 2 * time.Second
	restartMaxDelay     = 30 * time.Second
	restartResetAfter   = 90 * time.Second
	shutdownTimeout     = 15 * time.Second
	viewerLeaseTTL      = time.Minute
	defaultReapInterval = 5 * time.Second
	obsTouchIntervalNs  = int64(250 * time.Millisecond)
)

type RestartPolicy struct {
	MaxAttempts int
	BaseDelay   time.Duration
	MaxDelay    time.Duration
	ResetAfter  time.Duration
}

type Catalog interface {
	Config() config.File
	ActiveChannels() []config.Channel
	Get(string) (config.Channel, bool)
	SourceURL(config.Channel) (string, error)
	Upstream(config.Channel) (config.Upstream, error)
}

func defaultRestartPolicy() RestartPolicy {
	return RestartPolicy{
		MaxAttempts: maxDashRestarts,
		BaseDelay:   restartBaseDelay,
		MaxDelay:    restartMaxDelay,
		ResetAfter:  restartResetAfter,
	}
}

type spawnGate chan struct{}

func newSpawnGate(n int) spawnGate {
	if n <= 0 {
		n = 1
	}
	return make(spawnGate, n)
}

func (g spawnGate) Acquire(ctx context.Context) (func(), error) {
	select {
	case g <- struct{}{}:
		return func() { <-g }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type Manager struct {
	cat             Catalog
	pull            *pull.Client
	obs             *observe.Service
	egress          *proxyegress.Router
	dataDir         string
	sessionDir      string
	ffmpeg          config.FFmpeg
	keys            []config.KeyPair
	resolver        *resolver.Service
	log             *slog.Logger
	spawn           spawnGate
	pack            packager.Packager
	ffmpegAvailable bool

	mu              sync.RWMutex
	sessions        map[string]*Session
	inflight        map[string]*startWait
	reloading       map[string]struct{}
	reloadPending   map[string]bool
	autostarting    map[string]struct{}
	viewers         map[string]map[string]time.Time
	started         bool
	closing         bool
	restart         RestartPolicy
	reapInterval    time.Duration
	watchers        sync.WaitGroup
	lifecycleCtx    context.Context
	lifecycleCancel context.CancelFunc
	shutdownOnce    sync.Once
	shutdownDone    chan struct{}
}

type startWait struct {
	done    chan struct{}
	sess    *Session
	err     error
	cancel  context.CancelFunc
	stopped bool
}

type Session struct {
	channelID    string
	lastTouch    atomic.Int64
	lastObsTouch atomic.Int64

	Channel   config.Channel
	SourceURL string
	Upstream  config.Upstream
	Mode      string
	StartedAt time.Time

	mu              sync.RWMutex
	workDir         string
	errors          int
	lastError       string
	failureStage    string
	failureCategory string
	upstreamStatus  int
	sourceResolveMS int64
	engine          string
	packMode        string
	fallbackReason  string
	state           string
	job             packager.Job
	publication     packager.Publication
	generation      string
	restarts        int
	lastOK          time.Time

	cancel context.CancelFunc
	ctx    context.Context
}

func (s *Session) lastTouchTime() time.Time {
	ns := s.lastTouch.Load()
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns)
}

func (s *Session) Publication() packager.Publication {
	publication, _ := s.PublicationSnapshot()
	return publication
}

func (s *Session) PublicationSnapshot() (packager.Publication, string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.publication, s.generation
}

func (s *Session) LiveSnapshot() (packager.Publication, string, int) {
	s.mu.RLock()
	pub := s.publication
	gen := s.generation
	maxViewers := s.Channel.MaxViewers
	s.mu.RUnlock()
	return pub, gen, maxViewers
}

func (s *Session) State() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state
}

func (s *Session) SourceSnapshot() (config.Channel, string, config.Upstream, string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Channel, s.SourceURL, s.Upstream, s.Mode
}

func NewManager(cat Catalog, pullClient *pull.Client, obs *observe.Service, dataDir string, ff config.FFmpeg, keys []config.KeyPair, log *slog.Logger, egress *proxyegress.Router) *Manager {
	m := newManager(cat, pullClient, obs, dataDir, ff, keys, log, egress)
	m.pack = m.newPackager()
	return m
}

func NewNativeManager(cat Catalog, pullClient *pull.Client, obs *observe.Service, dataDir string, ff config.FFmpeg, keys []config.KeyPair, log *slog.Logger, egress *proxyegress.Router) *Manager {
	m := newManager(cat, pullClient, obs, dataDir, ff, keys, log, egress)
	m.pack = m.newNativePackager()
	return m
}

func newManager(cat Catalog, pullClient *pull.Client, obs *observe.Service, dataDir string, ff config.FFmpeg, keys []config.KeyPair, log *slog.Logger, egress *proxyegress.Router) *Manager {
	if log == nil {
		log = slog.Default()
	}
	lifecycleCtx, lifecycleCancel := context.WithCancel(context.Background())
	sessionDir := strings.TrimSpace(os.Getenv("KILN_SESSION_DIR"))
	if sessionDir == "" {
		sessionDir = filepath.Join(dataDir, "sessions")
	}
	cfg := cat.Config()
	resSvc := resolver.New(resolver.Options{
		Profiles:           cfg.Resolvers,
		DefaultKeyResolver: cfg.Packager.KeyResolver,
		StaticKeys:         keys,
		KeysFile:           cfg.Packager.KeysFile,
		Router:             egress,
		AllowedHosts:       cfg.ExplicitAllowedHostSet(),
		TrustProxyDNS:      cfg.Egress.TrustProxyDNS,
		UserAgent:          version.UserAgent(""),
	})
	if obs != nil {
		obs.SetResolverStats(func() observe.ResolverStat {
			st := resSvc.Stats()
			return observe.ResolverStat{
				SourceRequests:   st.SourceRequests,
				SourceCacheHits:  st.SourceCacheHits,
				SourceErrors:     st.SourceErrors,
				KeyRequests:      st.KeyRequests,
				KeyCacheHits:     st.KeyCacheHits,
				KeyErrors:        st.KeyErrors,
				DynamicKeysTotal: st.DynamicKeysTotal,
			}
		})
	}
	m := &Manager{
		cat:             cat,
		pull:            pullClient,
		obs:             obs,
		egress:          egress,
		dataDir:         dataDir,
		sessionDir:      sessionDir,
		ffmpeg:          ff,
		keys:            append([]config.KeyPair(nil), keys...),
		resolver:        resSvc,
		log:             log,
		spawn:           newSpawnGate(ff.MaxStarts),
		sessions:        map[string]*Session{},
		inflight:        map[string]*startWait{},
		reloading:       map[string]struct{}{},
		reloadPending:   map[string]bool{},
		autostarting:    map[string]struct{}{},
		viewers:         map[string]map[string]time.Time{},
		restart:         defaultRestartPolicy(),
		reapInterval:    defaultReapInterval,
		lifecycleCtx:    lifecycleCtx,
		lifecycleCancel: lifecycleCancel,
		shutdownDone:    make(chan struct{}),
	}
	return m
}

func (m *Manager) newPackager() packager.Packager {
	native := m.newNativePackager()
	var ffmpeg packager.Packager
	if err := packager.CheckFFmpegDependency(m.ffmpeg); err != nil {
		m.log.Info("ffmpeg compatibility engine unavailable",
			"dependency", m.ffmpeg.Dependency(), "err", err)
	} else {
		m.ffmpegAvailable = true
		ffmpeg = packager.NewFFmpegAdapter(m.ffmpeg, m.pull, m.egress, m.spawn)
	}
	return packager.NewAdaptivePackager(native, ffmpeg, m.log)
}

func (m *Manager) newNativePackager() *packager.NativeAdapter {
	cfg := m.cat.Config().Packager
	native := packager.NewNativeAdapter(
		packager.NewPullFetcher(m.pull, cfg.MaxSegmentBytes),
		cfg.PlaylistSize,
		time.Duration(cfg.GraceSec)*time.Second,
	)
	native.StartSegments = cfg.StartSegments
	native.Prefetch = cfg.PrefetchSegments
	native.MaxSegmentBytes = cfg.MaxSegmentBytes
	native.PrimaryTrackHold = time.Duration(cfg.PrimaryTrackHoldSec) * time.Second
	native.StallTimeout = time.Duration(cfg.StallTimeoutSec) * time.Second
	native.ReanchorAfter = time.Duration(cfg.ReanchorSec) * time.Second
	native.RenditionIdle = time.Duration(cfg.RenditionIdleSec) * time.Second
	native.SegmentFetchCap = time.Duration(cfg.SegmentFetchCapSec) * time.Second
	native.ManifestRetries = cfg.ManifestFetchRetries
	native.LLHLS = cfg.LLHLS
	native.PartTarget = time.Duration(cfg.PartTargetMS) * time.Millisecond
	native.SetInflightBytes(cfg.InflightBytes)
	return native
}

func (m *Manager) FFmpegAvailable() bool {
	return m.ffmpegAvailable
}

func (m *Manager) SetPackager(p packager.Packager) {
	m.mu.Lock()
	m.pack = p
	m.mu.Unlock()
}

func (m *Manager) SetRestartPolicy(policy RestartPolicy) {
	defaults := defaultRestartPolicy()
	if policy.MaxAttempts <= 0 {
		policy.MaxAttempts = defaults.MaxAttempts
	}
	if policy.BaseDelay <= 0 {
		policy.BaseDelay = defaults.BaseDelay
	}
	if policy.MaxDelay <= 0 {
		policy.MaxDelay = defaults.MaxDelay
	}
	if policy.MaxDelay < policy.BaseDelay {
		policy.MaxDelay = policy.BaseDelay
	}
	if policy.ResetAfter <= 0 {
		policy.ResetAfter = defaults.ResetAfter
	}
	m.mu.Lock()
	m.restart = policy
	m.mu.Unlock()
}

func (m *Manager) SetReapInterval(d time.Duration) {
	if d <= 0 {
		d = defaultReapInterval
	}
	m.mu.Lock()
	m.reapInterval = d
	m.mu.Unlock()
}

func (m *Manager) Start(ctx context.Context) {
	m.mu.Lock()
	if m.closing || m.started {
		m.mu.Unlock()
		return
	}
	m.started = true
	stale := m.staleSessionDirsLocked()
	m.watchers.Add(2)
	m.mu.Unlock()
	m.removeStaleSessionDirs(stale)
	go func() {
		defer m.watchers.Done()
		m.reaper(ctx)
	}()
	go func() {
		defer m.watchers.Done()
		m.autostart(ctx)
	}()
}

func (m *Manager) staleSessionDirsLocked() []string {
	rawDir := strings.TrimSpace(m.sessionDir)
	if rawDir == "" {
		return nil
	}
	cleanSession, err := filepath.Abs(rawDir)
	if err != nil {
		return nil
	}
	if cleanSession == filepath.VolumeName(cleanSession)+string(filepath.Separator) {
		return nil
	}
	if strings.TrimSpace(m.dataDir) != "" {
		cleanData, dErr := filepath.Abs(m.dataDir)
		if dErr != nil || pathWithin(cleanData, cleanSession) {
			m.log.Warn("session directory sweep skipped: session dir contains the data dir", "dir", cleanSession)
			return nil
		}
	}
	entries, err := os.ReadDir(cleanSession)
	if err != nil {
		if !os.IsNotExist(err) {
			m.log.Warn("session directory sweep skipped", "dir", cleanSession, "err", err)
		}
		return nil
	}
	activeDirs := make(map[string]struct{}, len(m.sessions))
	for _, s := range m.sessions {
		s.mu.RLock()
		if s.workDir != "" {
			if abs, aErr := filepath.Abs(s.workDir); aErr == nil {
				activeDirs[abs] = struct{}{}
			}
		}
		s.mu.RUnlock()
	}
	var stale []string
	for _, chEntry := range entries {
		if !chEntry.IsDir() || config.ValidateChannelID(chEntry.Name()) != nil {
			continue
		}
		chDir := filepath.Join(cleanSession, chEntry.Name())
		gens, gErr := os.ReadDir(chDir)
		if gErr != nil {
			continue
		}
		for _, genEntry := range gens {
			if !genEntry.IsDir() || !generationName(genEntry.Name()) {
				continue
			}
			genPath := filepath.Join(chDir, genEntry.Name())
			if _, active := activeDirs[genPath]; !active {
				stale = append(stale, genPath)
			}
		}
	}
	return stale
}

func (m *Manager) removeStaleSessionDirs(stale []string) {
	removed := 0
	parents := make(map[string]struct{}, len(stale))
	for _, genPath := range stale {
		if err := os.RemoveAll(genPath); err != nil {
			m.log.Warn("stale session workdir cleanup failed", "path", genPath, "err", err)
			continue
		}
		removed++
		parents[filepath.Dir(genPath)] = struct{}{}
	}
	for dir := range parents {
		_ = os.Remove(dir)
	}
	if removed > 0 {
		m.log.Info("swept stale session directories", "removed", removed)
	}
}

func pathWithin(target, root string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func generationName(name string) bool {
	if len(name) == 24 && isLowerHex(name) {
		return true
	}
	left, right, ok := strings.Cut(name, "-")
	return ok && left != "" && right != "" && isLowerHex(left) && isLowerHex(right)
}

func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func (m *Manager) Pull() *pull.Client { return m.pull }

func (m *Manager) Resolver() *resolver.Service { return m.resolver }

func (m *Manager) ReloadResolvers(profiles []config.ResolverProfile, defaultKeyResolver string, trustProxyDNS bool) {
	if m.resolver != nil {
		m.resolver.Reload(profiles, defaultKeyResolver, trustProxyDNS)
	}
}

func (m *Manager) RefreshResolverTransports() {
	if m.resolver != nil {
		m.resolver.RefreshTransports()
	}
}

func (m *Manager) HasSourceResolver(ch config.Channel) bool {
	return m.resolver != nil && m.resolver.HasSourceResolver(ch)
}

func (m *Manager) ResolveChannelSource(ctx context.Context, ch config.Channel, baseSourceURL, reason string, forceRefresh bool) (resolver.ResolvedSource, error) {
	baseHeaders := m.HeadersFor(ch)
	if m.resolver == nil {
		return resolver.ResolvedSource{
			SourceURL: baseSourceURL,
			UserAgent: ch.UserAgent,
			Headers:   baseHeaders,
			Static:    true,
		}, nil
	}
	return m.resolver.ResolveSource(ctx, resolver.SourceQuery{
		Channel:       ch,
		BaseSourceURL: baseSourceURL,
		BaseUserAgent: ch.UserAgent,
		BaseHeaders:   baseHeaders,
		Reason:        reason,
		ForceRefresh:  forceRefresh,
	})
}

func (m *Manager) Warmup(channelID string) error {
	m.mu.RLock()
	closing := m.closing
	existing, ok := m.sessions[channelID]
	m.mu.RUnlock()
	if closing {
		return context.Canceled
	}
	if ok {
		m.touch(existing)
		return nil
	}

	ch, src, up, err := m.resolve(channelID)
	if err != nil {
		return err
	}

	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()
		return context.Canceled
	}
	if s, ok := m.sessions[channelID]; ok {
		m.mu.Unlock()
		m.touch(s)
		return nil
	}
	if _, ok := m.inflight[channelID]; ok {
		m.mu.Unlock()
		return nil
	}
	w, s := m.beginStartLocked(ch, src, up)
	m.mu.Unlock()

	go func() {
		if _, err := m.finishStart(channelID, w, s); err != nil && err != context.Canceled {
			m.log.Error("session warmup failed", "channel", channelID, "err", err)
		}
	}()
	return nil
}

func (m *Manager) ReloadChannel(channelID string) bool {
	return m.reloadChannel(channelID, false)
}

func (m *Manager) RestartChannelMedia(channelID string) bool {
	return m.reloadChannel(channelID, true)
}

func (m *Manager) reloadChannel(channelID string, force bool) bool {
	ch, src, up, err := m.resolve(channelID)
	if err != nil || ch.Disabled {
		return false
	}
	m.mu.Lock()
	s, ok := m.sessions[channelID]
	if !ok {
		m.mu.Unlock()
		return false
	}
	if _, busy := m.reloading[channelID]; busy {
		m.reloadPending[channelID] = m.reloadPending[channelID] || force
		m.mu.Unlock()
		return true
	}
	s.mu.RLock()
	oldCh := s.Channel
	oldSrc := s.SourceURL
	oldUp := s.Upstream
	oldState := s.state
	oldJob := s.job
	oldWorkDir := s.workDir
	s.mu.RUnlock()
	if !force && ch.Ingress == "dash" && oldCh.Ingress == "dash" && oldJob != nil &&
		(oldState == "running" || oldState == "starting") &&
		m.dashMediaEqual(oldCh, oldSrc, oldUp, ch, src, up) {
		s.mu.Lock()
		s.Channel = ch
		s.SourceURL = src
		s.Upstream = up
		s.Mode = ch.Ingress
		s.mu.Unlock()
		m.publish(s)
		m.mu.Unlock()
		return true
	}
	if m.resolver != nil && (force || oldCh.Resolver != ch.Resolver || oldSrc != src) {
		m.resolver.InvalidateSource(channelID)
	}
	if ch.Ingress != "dash" {
		s.mu.Lock()
		s.Channel = ch
		s.SourceURL = src
		s.Upstream = up
		s.Mode = ch.Ingress
		s.job = nil
		s.publication = nil
		s.workDir = ""
		s.engine = ""
		s.packMode = ""
		s.fallbackReason = ""
		s.lastError = ""
		s.lastOK = time.Now()
		s.state = "running"
		s.mu.Unlock()
		m.publish(s)
		if oldJob != nil || oldWorkDir != "" {
			m.watchers.Add(1)
		}
		m.mu.Unlock()
		if oldJob != nil || oldWorkDir != "" {
			go func() {
				defer m.watchers.Done()
				cleanupJob(oldJob, oldWorkDir)
			}()
		}
		return true
	}
	m.reloading[channelID] = struct{}{}
	candidate := &Session{channelID: ch.ID, Channel: ch, SourceURL: src, Upstream: up, Mode: ch.Ingress, StartedAt: s.StartedAt, ctx: s.ctx}
	m.watchers.Add(1)
	m.mu.Unlock()

	go func() {
		defer m.watchers.Done()
		started, startErr := m.launchDash(candidate)
		m.mu.Lock()
		delete(m.reloading, channelID)
		pendingForce, pending := m.reloadPending[channelID]
		delete(m.reloadPending, channelID)
		if startErr != nil {
			current := m.currentJobLocked(channelID, s, oldJob)
			m.mu.Unlock()
			if current {
				m.log.Error("channel reload failed; keeping current publication", "channel", channelID, "err", startErr)
			}
			if pending {
				m.reloadChannel(channelID, pendingForce)
			}
			return
		}
		if !m.currentJobLocked(channelID, s, oldJob) {
			m.mu.Unlock()
			cleanupDashStart(started)
			if pending {
				m.reloadChannel(channelID, pendingForce)
			}
			return
		}
		s.mu.Lock()
		oldWorkDir := s.workDir
		s.Channel = ch
		s.SourceURL = src
		s.Upstream = up
		s.Mode = ch.Ingress
		s.installLocked(started)
		s.mu.Unlock()
		m.publish(s)
		if ch.RestartOnFailure {
			m.startWatcherLocked(channelID, s, started.job)
		}
		m.mu.Unlock()
		cleanupJob(oldJob, oldWorkDir)
		if pending {
			m.reloadChannel(channelID, pendingForce)
		}
	}()
	return true
}

func (m *Manager) dashMediaEqual(oldCh config.Channel, oldSrc string, oldUp config.Upstream, newCh config.Channel, newSrc string, newUp config.Upstream) bool {
	cfg := m.cat.Config()
	return oldCh.Ingress == newCh.Ingress &&
		oldSrc == newSrc &&
		oldCh.Upstream == newCh.Upstream &&
		oldCh.Path == newCh.Path &&
		oldCh.UserAgent == newCh.UserAgent &&
		oldCh.RestartOnFailure == newCh.RestartOnFailure &&
		oldCh.PreferHeight == newCh.PreferHeight &&
		cfg.EngineFor(oldCh) == cfg.EngineFor(newCh) &&
		oldCh.Resolver == newCh.Resolver &&
		cfg.UpgradeInsecureRedirectsFor(oldCh) == cfg.UpgradeInsecureRedirectsFor(newCh) &&
		oldUp.ID == newUp.ID &&
		oldUp.BaseURL == newUp.BaseURL &&
		maps.Equal(oldUp.Headers, newUp.Headers) &&
		maps.Equal(oldCh.Headers, newCh.Headers) &&
		slices.Equal(oldCh.PreferredAudioLanguages, newCh.PreferredAudioLanguages) &&
		trackSelectionEqual(oldCh.Selection, newCh.Selection)
}

func trackSelectionEqual(a, b config.TrackSelection) bool {
	return a.Video == b.Video &&
		a.Subtitles == b.Subtitles &&
		a.Audio.Mode == b.Audio.Mode &&
		a.Audio.Track == b.Audio.Track &&
		slices.Equal(a.Audio.PreferredLanguages, b.Audio.PreferredLanguages)
}

func (m *Manager) recordFailureLocked(s *Session, defaultStage string, err error) {
	stage, category, code := packager.ClassifyError(defaultStage, err)
	s.failureStage = stage
	s.failureCategory = category
	s.upstreamStatus = code
	if m.obs != nil {
		m.obs.RecordFailure(stage, category)
	}
}

func (m *Manager) Acquire(channelID string) (*Session, error) {
	m.mu.RLock()
	closing := m.closing
	s, ok := m.sessions[channelID]
	m.mu.RUnlock()
	if closing {
		return nil, context.Canceled
	}
	if ok {
		m.touch(s)
		return s, nil
	}

	ch, src, up, err := m.resolve(channelID)
	if err != nil {
		return nil, err
	}

	for {
		m.mu.Lock()
		if m.closing {
			m.mu.Unlock()
			return nil, context.Canceled
		}
		if s, ok := m.sessions[channelID]; ok {
			m.mu.Unlock()
			m.touch(s)
			return s, nil
		}
		if w, ok := m.inflight[channelID]; ok {
			m.mu.Unlock()
			<-w.done
			if w.err != nil {
				return nil, w.err
			}
			if w.sess != nil {
				m.mu.RLock()
				cur, ok := m.sessions[channelID]
				m.mu.RUnlock()
				if ok {
					m.touch(cur)
					return cur, nil
				}
				return w.sess, nil
			}
			continue
		}
		w, s := m.beginStartLocked(ch, src, up)
		m.mu.Unlock()
		return m.finishStart(channelID, w, s)
	}
}

func (m *Manager) AdmitViewer(channelID, viewerID string) error {
	ch, ok := m.cat.Get(channelID)
	if !ok {
		return ErrNotFound
	}
	if ch.MaxViewers <= 0 {
		return nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	active := m.activeViewersLocked(channelID, now)
	if active == nil {
		active = map[string]time.Time{}
		m.viewers[channelID] = active
	}
	if _, ok := active[viewerID]; !ok && len(active) >= ch.MaxViewers {
		return ErrViewerLimit
	}
	active[viewerID] = now
	return nil
}

func (m *Manager) RefreshViewer(channelID, viewerID string) error {
	ch, ok := m.cat.Get(channelID)
	if !ok {
		return ErrNotFound
	}
	if ch.MaxViewers <= 0 {
		return nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	active := m.activeViewersLocked(channelID, now)
	if _, ok := active[viewerID]; !ok {
		return ErrViewerLease
	}
	active[viewerID] = now
	return nil
}

func (m *Manager) activeViewersLocked(channelID string, now time.Time) map[string]time.Time {
	active := m.viewers[channelID]
	cutoff := now.Add(-viewerLeaseTTL)
	for id, touchedAt := range active {
		if touchedAt.Before(cutoff) {
			delete(active, id)
		}
	}
	return active
}

func (m *Manager) resolve(channelID string) (config.Channel, string, config.Upstream, error) {
	ch, ok := m.cat.Get(channelID)
	if !ok {
		return config.Channel{}, "", config.Upstream{}, ErrNotFound
	}
	src, err := m.cat.SourceURL(ch)
	if err != nil {
		return config.Channel{}, "", config.Upstream{}, err
	}
	up, err := m.cat.Upstream(ch)
	if err != nil {
		return config.Channel{}, "", config.Upstream{}, err
	}
	return ch, src, up, nil
}

func (m *Manager) beginStartLocked(ch config.Channel, src string, up config.Upstream) (*startWait, *Session) {
	sctx, cancel := context.WithCancel(context.Background())
	now := time.Now()
	nowNs := now.UnixNano()
	s := &Session{
		channelID:  ch.ID,
		Channel:    ch,
		SourceURL:  src,
		Upstream:   up,
		Mode:       ch.Ingress,
		StartedAt:  now,
		state:      "starting",
		generation: newGeneration(),
		cancel:     cancel,
		ctx:        sctx,
	}
	s.lastTouch.Store(nowNs)
	s.lastObsTouch.Store(nowNs)
	w := &startWait{done: make(chan struct{}), sess: s, cancel: cancel}
	m.inflight[ch.ID] = w
	m.publish(s)
	return w, s
}

func (m *Manager) finishStart(channelID string, w *startWait, s *Session) (*Session, error) {
	var started *dashStart
	var startErr error
	if s.Channel.Ingress == "dash" {
		started, startErr = m.launchDash(s)
	}

	m.mu.Lock()
	current := m.inflight[channelID] == w
	if current {
		delete(m.inflight, channelID)
	}
	if w.stopped || !current {
		w.cancel()
		w.err = context.Canceled
		m.mu.Unlock()
		cleanupDashStart(started)
		close(w.done)
		return nil, context.Canceled
	}
	if startErr != nil {
		w.cancel()
		s.mu.Lock()
		s.lastError = startErr.Error()
		m.recordFailureLocked(s, packager.StageManifestFetch, startErr)
		s.state = "failed"
		s.mu.Unlock()
		m.publish(s)
		w.err = startErr
		close(w.done)
		m.mu.Unlock()
		return nil, startErr
	}
	if existing, ok := m.sessions[channelID]; ok {
		w.cancel()
		w.sess = existing
		m.mu.Unlock()
		m.touch(existing)
		cleanupDashStart(started)
		close(w.done)
		return existing, nil
	}
	if started != nil {
		s.install(started)
	} else {
		s.mu.Lock()
		s.state = "running"
		s.lastOK = time.Now()
		s.mu.Unlock()
	}
	m.sessions[channelID] = s
	m.publish(s)
	if started != nil && s.Channel.RestartOnFailure {
		m.startWatcherLocked(channelID, s, started.job)
	}
	engine, packMode, fallbackReason := "", "", ""
	if started != nil {
		engine = started.engine
		packMode = started.packMode
		fallbackReason = started.fallbackReason
	}
	close(w.done)
	m.mu.Unlock()
	channel, _, _, _ := s.SourceSnapshot()
	m.log.Info("session started", "channel", channelID, "ingress", channel.Ingress,
		"engine", engine, "pack_mode", packMode, "fallback_reason", fallbackReason)
	return s, nil
}

type dashStart struct {
	job             packager.Job
	publication     packager.Publication
	generation      string
	workDir         string
	engine          string
	packMode        string
	fallbackReason  string
	sourceResolveMS int64
}

func (m *Manager) launchDash(s *Session) (*dashStart, error) {
	ch, sourceURL, upstream, _ := s.SourceSnapshot()
	if err := config.ValidateChannelID(ch.ID); err != nil {
		return nil, apperr.Wrap(apperr.CodeInvalid, 400, "invalid channel id", err)
	}
	cfg := m.cat.Config()
	var knownKeys []config.KeyPair
	hasKeyRes := false
	if m.resolver != nil {
		knownKeys = m.resolver.AllKnownKeys()
		hasKeyRes = m.resolver.HasKeyResolver(ch)
	} else {
		knownKeys = append([]config.KeyPair(nil), m.keys...)
	}
	allowClear := cfg.Packager.AllowClearDASH
	if len(knownKeys) == 0 && !hasKeyRes && !allowClear {
		return nil, apperr.New(apperr.CodeInvalid, 400, "no global keys configured")
	}

	baseHeaders := maps.Clone(upstream.Headers)
	if baseHeaders == nil {
		baseHeaders = map[string]string{}
	}
	maps.Copy(baseHeaders, ch.Headers)

	effectiveURL := sourceURL
	effectiveUA := ch.UserAgent
	effectiveHeaders := baseHeaders
	var sourceResolveMS int64
	var stageCtxMu sync.RWMutex
	var stageCtx []byte

	var refreshSourceFn packager.SourceRefreshFunc
	var resolveKeysFn packager.KeyResolveFunc

	if m.resolver != nil && m.resolver.HasSourceResolver(ch) {
		t0 := time.Now()
		resolved, rErr := m.resolver.ResolveSource(s.ctx, resolver.SourceQuery{
			Channel:       ch,
			BaseSourceURL: sourceURL,
			BaseUserAgent: ch.UserAgent,
			BaseHeaders:   baseHeaders,
			Reason:        resolver.ReasonStartup,
		})
		sourceResolveMS = time.Since(t0).Milliseconds()
		if rErr != nil {
			return nil, packager.WrapStageError(packager.StageSourceResolve, rErr)
		}
		effectiveURL = resolved.SourceURL
		effectiveUA = resolved.UserAgent
		effectiveHeaders = resolved.Headers
		stageCtx = slices.Clone(resolved.Context)

		refreshSourceFn = func(rCtx context.Context, reason string) (packager.ResolvedAuth, error) {
			ref, err := m.resolver.ResolveSource(rCtx, resolver.SourceQuery{
				Channel:       ch,
				BaseSourceURL: sourceURL,
				BaseUserAgent: ch.UserAgent,
				BaseHeaders:   baseHeaders,
				Reason:        reason,
				ForceRefresh:  true,
			})
			if err != nil {
				return packager.ResolvedAuth{}, err
			}
			stageCtxMu.Lock()
			stageCtx = slices.Clone(ref.Context)
			stageCtxMu.Unlock()
			return packager.ResolvedAuth{
				SourceURL: ref.SourceURL,
				UserAgent: ref.UserAgent,
				Headers:   ref.Headers,
			}, nil
		}
	}

	if m.resolver != nil {
		resolveKeysFn = func(kCtx context.Context, curSourceURL string, kids []string, protections []mpd.ProtectionInfo) ([]config.KeyPair, error) {
			stageCtxMu.RLock()
			curCtx := slices.Clone(stageCtx)
			stageCtxMu.RUnlock()
			res, err := m.resolver.ResolveKeys(kCtx, resolver.KeyQuery{
				Channel:     ch,
				SourceURL:   curSourceURL,
				KIDs:        kids,
				Protections: protections,
				Context:     curCtx,
			})
			if err != nil {
				return nil, err
			}
			return res.Keys, nil
		}
	}

	generation := newGeneration()
	work := filepath.Join(m.sessionDir, ch.ID, generation)

	prefer := m.ffmpeg.PreferHeight
	if ch.PreferHeight > 0 {
		prefer = ch.PreferHeight
	}
	m.mu.RLock()
	engine := m.pack
	m.mu.RUnlock()
	job, err := engine.Start(s.ctx, packager.Request{
		ChannelID:                ch.ID,
		SourceURL:                effectiveURL,
		Keys:                     knownKeys,
		AllowClear:               allowClear,
		Headers:                  effectiveHeaders,
		UserAgent:                effectiveUA,
		WorkDir:                  work,
		PreferHeight:             prefer,
		PreferredAudioLanguages:  append([]string(nil), ch.PreferredAudioLanguages...),
		Selection:                ch.Selection,
		Engine:                   cfg.EngineFor(ch),
		UpgradeInsecureRedirects: cfg.UpgradeInsecureRedirectsFor(ch),
		SourceResolveMS:          sourceResolveMS,
		RefreshSource:            refreshSourceFn,
		ResolveKeys:              resolveKeysFn,
		Log:                      m.log.With("channel", ch.ID),
	})
	if err != nil {
		_ = os.RemoveAll(work)
		_ = os.Remove(filepath.Dir(work))
		if _, ok := apperr.As(err); ok {
			return nil, packager.WrapStageError("", err)
		}
		return nil, packager.WrapStageError("", apperr.Wrap(apperr.CodeUpstream, 502, "dash packager failed", err))
	}
	if job == nil {
		_ = os.RemoveAll(work)
		_ = os.Remove(filepath.Dir(work))
		return nil, apperr.New(apperr.CodeUpstream, 502, "dash packager returned no job")
	}
	return &dashStart{
		job:             job,
		publication:     job.Publication(),
		generation:      generation,
		workDir:         work,
		engine:          job.Engine(),
		packMode:        job.PackMode(),
		fallbackReason:  job.FallbackReason(),
		sourceResolveMS: sourceResolveMS,
	}, nil
}

func (s *Session) install(started *dashStart) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.installLocked(started)
}

func (s *Session) installLocked(started *dashStart) {
	s.job = started.job
	s.publication = started.publication
	s.generation = started.generation
	s.workDir = started.workDir
	s.engine = started.engine
	s.packMode = started.packMode
	s.fallbackReason = started.fallbackReason
	s.sourceResolveMS = started.sourceResolveMS
	s.lastError = ""
	s.failureStage = ""
	s.failureCategory = ""
	s.upstreamStatus = 0
	s.lastOK = time.Now()
	s.state = "running"
}

func (m *Manager) startWatcherLocked(channelID string, s *Session, job packager.Job) {
	m.watchers.Add(1)
	go func() {
		defer m.watchers.Done()
		m.watchJob(channelID, s, job)
	}()
}

func (m *Manager) watchJob(channelID string, s *Session, failedJob packager.Job) {
	select {
	case <-failedJob.Done():
	case <-s.ctx.Done():
		return
	}
	if failedJob.IntentionalStop() {
		return
	}

	m.mu.Lock()
	if !m.currentJobLocked(channelID, s, failedJob) {
		m.mu.Unlock()
		return
	}
	channel, _, _, _ := s.SourceSnapshot()
	if channel.OnDemand {
		idle := m.cat.Config().IdleTimeout(channel)
		if time.Since(s.lastTouchTime()) > idle {
			m.log.Info("session idle end", "channel", channelID)
			cleanup := m.detachLocked(channelID, s, true)
			m.mu.Unlock()
			cleanup.run()
			return
		}
	}
	policy := m.restart
	rawErr := failedJob.Err()
	failure := errString(rawErr)
	s.mu.Lock()
	if !s.lastOK.IsZero() && time.Since(s.lastOK) >= policy.ResetAfter {
		s.restarts = 0
	}
	s.errors++
	s.lastError = failure
	m.recordFailureLocked(s, packager.StageTimelineStall, rawErr)
	s.state = "restarting"
	s.mu.Unlock()
	m.publish(s)
	m.mu.Unlock()

	for {
		m.mu.Lock()
		if !m.currentJobLocked(channelID, s, failedJob) {
			m.mu.Unlock()
			return
		}
		s.mu.Lock()
		if s.restarts >= policy.MaxAttempts {
			s.state = "failed"
			if s.lastError == "" {
				s.lastError = failure
			}
			s.mu.Unlock()
			cleanup := m.detachFailedLocked(channelID, s)
			m.log.Error("session restart budget exceeded", "channel", channelID,
				"attempts", policy.MaxAttempts, "err", failure)
			m.mu.Unlock()
			cleanup.run()
			return
		}
		s.restarts++
		attempt := s.restarts
		s.mu.Unlock()
		delay := restartDelay(policy, attempt)
		m.publish(s)
		m.mu.Unlock()

		m.log.Warn("session restarting", "channel", channelID, "attempt", attempt,
			"delay", delay.String(), "err", failure)
		select {
		case <-time.After(delay):
		case <-s.ctx.Done():
			return
		}

		if !m.isCurrentJob(channelID, s, failedJob) {
			return
		}
		started, err := m.launchDash(s)
		if err != nil {
			m.mu.Lock()
			if !m.currentJobLocked(channelID, s, failedJob) {
				m.mu.Unlock()
				return
			}
			s.mu.Lock()
			s.errors++
			s.lastError = err.Error()
			m.recordFailureLocked(s, packager.StageManifestFetch, err)
			s.mu.Unlock()
			failure = err.Error()
			m.publish(s)
			m.mu.Unlock()
			continue
		}

		m.mu.Lock()
		if !m.currentJobLocked(channelID, s, failedJob) {
			m.mu.Unlock()
			cleanupDashStart(started)
			return
		}
		s.mu.RLock()
		oldWorkDir := s.workDir
		s.mu.RUnlock()
		s.install(started)
		m.publish(s)
		m.startWatcherLocked(channelID, s, started.job)
		m.mu.Unlock()

		cleanupJob(failedJob, oldWorkDir)
		return
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func restartDelay(policy RestartPolicy, attempt int) time.Duration {
	delay := policy.BaseDelay
	for i := 1; i < attempt && delay < policy.MaxDelay; i++ {
		if delay > policy.MaxDelay/2 {
			return policy.MaxDelay
		}
		delay *= 2
	}
	if delay > policy.MaxDelay {
		return policy.MaxDelay
	}
	return delay
}

func (m *Manager) currentJobLocked(channelID string, s *Session, job packager.Job) bool {
	if m.closing || m.sessions[channelID] != s {
		return false
	}
	s.mu.RLock()
	current := s.job == job
	s.mu.RUnlock()
	return current
}

func (m *Manager) isCurrentJob(channelID string, s *Session, job packager.Job) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.currentJobLocked(channelID, s, job)
}

func (m *Manager) touch(s *Session) {
	now := time.Now()
	nowNs := now.UnixNano()
	s.lastTouch.Store(nowNs)
	if m.obs == nil {
		return
	}
	prev := s.lastObsTouch.Load()
	if nowNs-prev >= obsTouchIntervalNs && s.lastObsTouch.CompareAndSwap(prev, nowNs) {
		m.obs.TouchSession(s.channelID, now)
	}
}

type sessionCleanup struct {
	job     packager.Job
	workDir string
}

func (c sessionCleanup) run() {
	cleanupJob(c.job, c.workDir)
}

func (m *Manager) detachLocked(channelID string, s *Session, removeObservation bool) sessionCleanup {
	if m.sessions[channelID] == s {
		delete(m.sessions, channelID)
	}
	delete(m.viewers, channelID)
	s.cancel()
	s.mu.Lock()
	cleanup := sessionCleanup{job: s.job, workDir: s.workDir}
	s.job = nil
	s.publication = nil
	s.workDir = ""
	s.state = "stopped"
	s.mu.Unlock()
	if removeObservation {
		m.removePublished(channelID)
	}
	return cleanup
}

func (m *Manager) detachFailedLocked(channelID string, s *Session) sessionCleanup {
	if m.sessions[channelID] == s {
		delete(m.sessions, channelID)
	}
	s.cancel()
	s.mu.Lock()
	cleanup := sessionCleanup{job: s.job, workDir: s.workDir}
	s.job = nil
	s.publication = nil
	s.workDir = ""
	s.mu.Unlock()
	m.publish(s)
	return cleanup
}

func (m *Manager) removePublished(channelID string) {
	if m.obs != nil {
		m.obs.RemoveSession(channelID)
	}
}

func cleanupDashStart(started *dashStart) {
	if started != nil {
		cleanupJob(started.job, started.workDir)
	}
}

func cleanupJob(job packager.Job, workDir string) {
	if job != nil {
		_ = job.Stop()
	}
	if workDir != "" {
		_ = os.RemoveAll(workDir)
		_ = os.Remove(filepath.Dir(workDir))
	}
}

var generationFallback atomic.Uint64

func newGeneration() string {
	var value [12]byte
	if _, err := rand.Read(value[:]); err == nil {
		return hex.EncodeToString(value[:])
	}
	return fmt.Sprintf("%x-%x", time.Now().UnixNano(), generationFallback.Add(1))
}

func (m *Manager) Touch(channelID string) {
	m.mu.RLock()
	s, ok := m.sessions[channelID]
	m.mu.RUnlock()
	if ok {
		m.touch(s)
	}
}

func (m *Manager) TouchSession(s *Session) {
	if s != nil {
		m.touch(s)
	}
}

func (m *Manager) Get(channelID string) (*Session, bool) {
	m.mu.RLock()
	s, ok := m.sessions[channelID]
	m.mu.RUnlock()
	return s, ok
}

func (m *Manager) autostart(ctx context.Context) {
	var channels sync.WaitGroup
	for _, ch := range m.cat.ActiveChannels() {
		if !ch.Autostart {
			continue
		}
		channels.Add(1)
		go func(channelID string) {
			defer channels.Done()
			m.autostartChannel(ctx, channelID)
		}(ch.ID)
	}
	select {
	case <-ctx.Done():
	case <-m.lifecycleCtx.Done():
	}
	channels.Wait()
}

func (m *Manager) autostartChannel(ctx context.Context, channelID string) {
	m.mu.Lock()
	if _, running := m.autostarting[channelID]; running {
		m.mu.Unlock()
		return
	}
	m.autostarting[channelID] = struct{}{}
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.autostarting, channelID)
		m.mu.Unlock()
	}()
	attempt := 0
	for {
		if ch, ok := m.cat.Get(channelID); !ok || ch.Disabled || !ch.Autostart {
			return
		}
		if _, err := m.Acquire(channelID); err == nil {
			return
		} else if errors.Is(err, context.Canceled) {
			return
		} else {
			attempt++
			m.mu.RLock()
			policy := m.restart
			m.mu.RUnlock()
			delay := restartDelay(policy, attempt)
			m.log.Error("autostart failed", "channel", channelID, "attempt", attempt,
				"retry_in", delay.String(), "err", err)
			if !m.waitForRetry(ctx, delay) {
				return
			}
		}
	}
}

func (m *Manager) waitForRetry(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	case <-m.lifecycleCtx.Done():
		return false
	}
}

func (m *Manager) reaper(ctx context.Context) {
	m.mu.RLock()
	interval := m.reapInterval
	m.mu.RUnlock()
	if interval <= 0 {
		interval = defaultReapInterval
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			m.stopAll()
			return
		case <-m.lifecycleCtx.Done():
			return
		case <-t.C:
			m.reapOnce()
			m.refreshPublished()
		}
	}
}

func (m *Manager) refreshPublished() {
	if m.obs == nil {
		return
	}
	m.mu.RLock()
	sessions := make(map[string]*Session, len(m.sessions))
	for id, s := range m.sessions {
		sessions[id] = s
	}
	m.mu.RUnlock()

	for id, s := range sessions {
		stat := sessionStat(s)
		m.mu.RLock()
		if !m.closing && m.sessions[id] == s {
			m.obs.UpsertSession(stat)
		}
		m.mu.RUnlock()
	}
}

func (m *Manager) reapOnce() {
	m.mu.Lock()
	now := time.Now()
	cleanups := make([]sessionCleanup, 0)
	for id, s := range m.sessions {
		channel, _, _, _ := s.SourceSnapshot()
		if !channel.OnDemand {
			continue
		}
		idle := m.cat.Config().IdleTimeout(channel)
		if now.Sub(s.lastTouchTime()) > idle {
			m.log.Info("session stopped", "channel", id, "reason", "idle")
			cleanups = append(cleanups, m.detachLocked(id, s, true))
		}
	}
	m.mu.Unlock()
	for _, cleanup := range cleanups {
		cleanup.run()
	}
}

func (m *Manager) stopAll() {
	m.mu.Lock()
	cleanups := make([]sessionCleanup, 0, len(m.sessions))
	for id, s := range m.sessions {
		cleanups = append(cleanups, m.detachLocked(id, s, true))
	}
	m.mu.Unlock()
	for _, cleanup := range cleanups {
		cleanup.run()
	}
}

func (m *Manager) Shutdown() {
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := m.ShutdownContext(ctx); err != nil {
		m.log.Error("session shutdown did not complete", "err", err)
	}
}

func (m *Manager) ShutdownContext(ctx context.Context) error {
	m.shutdownOnce.Do(m.beginShutdown)
	select {
	case <-m.shutdownDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Manager) beginShutdown() {
	m.lifecycleCancel()
	m.mu.Lock()
	m.closing = true
	waits := make([]*startWait, 0, len(m.inflight))
	for id, wait := range m.inflight {
		wait.stopped = true
		wait.cancel()
		delete(m.inflight, id)
		m.removePublished(id)
		waits = append(waits, wait)
	}
	cleanups := make([]sessionCleanup, 0, len(m.sessions))
	for id, s := range m.sessions {
		cleanups = append(cleanups, m.detachLocked(id, s, true))
	}
	m.mu.Unlock()

	var shutdownGroup sync.WaitGroup
	shutdownGroup.Add(len(waits) + len(cleanups) + 1)
	for _, wait := range waits {
		go func(wait *startWait) {
			defer shutdownGroup.Done()
			<-wait.done
		}(wait)
	}
	for _, cleanup := range cleanups {
		go func(cleanup sessionCleanup) {
			defer shutdownGroup.Done()
			cleanup.run()
		}(cleanup)
	}
	go func() {
		defer shutdownGroup.Done()
		m.watchers.Wait()
	}()
	go func() {
		shutdownGroup.Wait()
		if m.resolver != nil {
			m.resolver.Close()
		}
		close(m.shutdownDone)
	}()
}

func (m *Manager) StopChannel(channelID string) bool {
	m.mu.Lock()
	delete(m.viewers, channelID)
	s, ok := m.sessions[channelID]
	if ok {
		cleanup := m.detachLocked(channelID, s, true)
		m.mu.Unlock()
		cleanup.run()
		return true
	}
	w, ok := m.inflight[channelID]
	if !ok {
		m.mu.Unlock()
		return false
	}
	w.stopped = true
	w.cancel()
	delete(m.inflight, channelID)
	m.removePublished(channelID)
	m.mu.Unlock()
	<-w.done
	return true
}

func (m *Manager) ReconcileChannels(ids []string) {
	if len(ids) == 0 {
		return
	}
	m.mu.RLock()
	liveDaemon := m.started && !m.closing
	m.mu.RUnlock()

	var toStart []string
	seen := make(map[string]struct{}, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}

		ch, ok := m.cat.Get(id)
		if !ok || ch.Disabled {
			m.StopChannel(id)
			continue
		}
		if m.ReloadChannel(id) {
			continue
		}
		if liveDaemon && ch.Autostart && !ch.OnDemand {
			m.mu.RLock()
			_, hasSess := m.sessions[id]
			_, hasWait := m.inflight[id]
			m.mu.RUnlock()
			if !hasSess && !hasWait {
				toStart = append(toStart, id)
			}
		}
	}
	if len(toStart) == 0 {
		return
	}

	m.mu.Lock()
	if m.closing || !m.started {
		m.mu.Unlock()
		return
	}
	m.watchers.Add(1)
	m.mu.Unlock()

	go func() {
		defer m.watchers.Done()
		const maxParallel = 4
		sem := make(chan struct{}, maxParallel)
		var wg sync.WaitGroup
		for _, id := range toStart {
			select {
			case <-m.lifecycleCtx.Done():
				wg.Wait()
				return
			case sem <- struct{}{}:
			}
			wg.Add(1)
			go func(channelID string) {
				defer wg.Done()
				err := func() error {
					defer func() { <-sem }()
					if m.lifecycleCtx.Err() != nil {
						return context.Canceled
					}
					_, err := m.Acquire(channelID)
					return err
				}()
				if err == nil || errors.Is(err, context.Canceled) {
					return
				}
				m.mu.RLock()
				policy := m.restart
				m.mu.RUnlock()
				delay := restartDelay(policy, 1)
				m.log.Error("persistent session start failed", "channel", channelID, "retry_in", delay.String(), "err", err)
				if m.waitForRetry(m.lifecycleCtx, delay) {
					m.autostartChannel(m.lifecycleCtx, channelID)
				}
			}(id)
		}
		wg.Wait()
	}()
}

func (m *Manager) publish(s *Session) {
	if m.obs == nil {
		return
	}
	m.obs.UpsertSession(sessionStat(s))
}

func sessionStat(s *Session) observe.SessionStat {
	lastTouch := s.lastTouchTime()
	s.mu.RLock()
	stat := observe.SessionStat{
		ChannelID:       s.Channel.ID,
		Mode:            s.Mode,
		Engine:          s.engine,
		PackMode:        s.packMode,
		FallbackReason:  s.fallbackReason,
		StartedAt:       s.StartedAt,
		LastTouch:       lastTouch,
		State:           s.state,
		Errors:          s.errors,
		LastError:       s.lastError,
		FailureStage:    s.failureStage,
		FailureCategory: s.failureCategory,
		UpstreamStatus:  s.upstreamStatus,
		SourceResolveMS: s.sourceResolveMS,
	}
	job := s.job
	s.mu.RUnlock()
	stat.Packager = packagerStat(job)
	return stat
}

func packagerStat(job packager.Job) *observe.PackagerStat {
	if job == nil {
		return nil
	}
	st := job.Stats()
	if st == (packager.Stats{}) {
		return nil
	}
	return &observe.PackagerStat{
		SegmentsPublished:  st.SegmentsPublished,
		PartsPublished:     st.PartsPublished,
		SegmentsFetched:    st.SegmentsFetched,
		SegmentFetchErrs:   st.SegmentFetchErrs,
		ManifestRefreshes:  st.ManifestRefreshes,
		ManifestErrs:       st.ManifestErrs,
		Discontinuities:    st.Discontinuities,
		Reanchors:          st.Reanchors,
		Reresolves:         st.Reresolves,
		TrackHolds:         st.TrackHolds,
		KeyMismatches:      st.KeyMismatches,
		DecryptSeconds:     st.DecryptSeconds,
		CacheBytes:         st.CacheBytes,
		CacheItems:         st.CacheItems,
		VideoFrontier:      st.VideoFrontier,
		AudioFrontier:      st.AudioFrontier,
		VideoTracks:        st.VideoTracks,
		AudioTracks:        st.AudioTracks,
		TextTracks:         st.TextTracks,
		ClockOffsetSeconds: st.ClockOffsetSeconds,
		ManifestFetchMS:    st.ManifestFetchMS,
		ClockSyncMS:        st.ClockSyncMS,
		KeyResolveMS:       st.KeyResolveMS,
		InitParseMS:        st.InitParseMS,
		FirstSegmentMS:     st.FirstSegmentMS,
		FirstPlayableMS:    st.FirstPlayableMS,
		DynamicKeys:        st.DynamicKeys,
		AuthRefreshes:      st.AuthRefreshes,
		LastManifestError:  st.LastManifestError,
	}
}

func (m *Manager) HeadersFor(ch config.Channel) map[string]string {
	if ch.Upstream == "" && len(ch.Headers) == 0 {
		return nil
	}
	up, err := m.cat.Upstream(ch)
	if err != nil {
		return ch.Headers
	}
	if len(up.Headers) == 0 && len(ch.Headers) == 0 {
		return nil
	}
	out := make(map[string]string, len(up.Headers)+len(ch.Headers))
	for k, v := range up.Headers {
		out[k] = v
	}
	for k, v := range ch.Headers {
		out[k] = v
	}
	return out
}
