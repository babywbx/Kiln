package packager

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"math/bits"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/babywbx/kiln/modules/apperr"
	"github.com/babywbx/kiln/modules/config"
	"github.com/babywbx/kiln/modules/packager/cmaf"
	"github.com/babywbx/kiln/modules/packager/hls"
	"github.com/babywbx/kiln/modules/packager/mpd"
	"github.com/babywbx/kiln/modules/subtitle"
	"github.com/babywbx/kiln/modules/timedmeta"
)

type Fetcher interface {
	Fetch(ctx context.Context, url string) (data []byte, finalURL string, err error)
}

type reservedFetcher interface {
	FetchReserved(ctx context.Context, url string, reserve func(int64) error) (data []byte, finalURL string, err error)
}

type manifestReservedFetcher interface {
	FetchManifestReserved(ctx context.Context, url string, reserve func(int64) error) (data []byte, finalURL string, err error)
}

const (
	trackVideo = "video-main"
	trackAudio = "audio-main"
)

func audioTrackName(i int, rep mpd.Representation, taken map[string]struct{}) string {
	if i == 0 {
		return trackAudio
	}
	name := "audio-" + slug(rep.Lang)
	if slug(rep.Lang) == "" {
		name = "audio-" + slug(rep.ID)
	}
	if _, clash := taken[name]; clash || name == "audio-" {
		name = fmt.Sprintf("audio-%d", i+1)
	}
	return name
}

func videoTrackName(i int, rep, primary mpd.Representation, taken map[string]struct{}) string {
	if rep.ID == primary.ID {
		return trackVideo
	}
	name := fmt.Sprintf("video-%dp", rep.Height)
	if rep.Height <= 0 {
		name = "video-" + slug(rep.ID)
	}
	if _, clash := taken[name]; clash || name == "video-" {
		name = fmt.Sprintf("video-variant-%d", i+1)
	}
	return name
}

func subtitleTrackName(i int, rep mpd.Representation, taken map[string]struct{}) string {
	language := subtitle.NormalizeLanguage(rep.Lang)
	name := "subtitle-" + slug(language.Tag)
	if _, clash := taken[name]; clash || name == "subtitle-" {
		name = fmt.Sprintf("subtitle-%d", i+1)
	}
	return name
}

func slug(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-' || r == '_':
			b.WriteByte('-')
		}
	}
	return b.String()
}

type Options struct {
	ManifestURL             string
	Dir                     string
	Keys                    cmaf.KeySet
	Fetcher                 Fetcher
	PreferHeight            int
	PreferredAudioLanguages []string
	Selection               config.TrackSelection
	PlaylistSize            int
	LLHLS                   bool
	PartTarget              time.Duration

	StartSegments int

	Prefetch        int
	DecryptWorkers  int
	MaxSegmentBytes int64
	Grace           time.Duration

	ReanchorAfter time.Duration

	RenditionIdle      time.Duration
	SegmentFetchCap    time.Duration
	ManifestRetries    int
	manifestRetryDelay time.Duration

	PrimaryTrackHold time.Duration

	StallTimeout time.Duration

	Gate            *byteGate
	InitPool        chan struct{}
	DownloadPool    chan struct{}
	DecryptPool     chan struct{}
	SourceResolveMS int64
	RefreshSource   SourceRefreshFunc
	ResolveKeys     KeyResolveFunc
	Now             func() time.Time
	Log             *slog.Logger
}

const (
	defaultStartSegments    = 3
	defaultPrefetch         = 3
	defaultMaxSegmentBytes  = 32 << 20
	defaultMaxInitBytes     = 4 << 20
	defaultReanchorAfter    = 30 * time.Second
	defaultPrimaryTrackHold = 12 * time.Second
	defaultStallTimeout     = 3 * time.Minute
	defaultRefreshInterval  = 2 * time.Second

	defaultInflightBytes = 96 << 20

	initialSegmentEstimate = 4 << 20
)

const (
	manifestFetchRetries                    = 2
	manifestRetryDelay                      = 100 * time.Millisecond
	defaultRenditionIdle                    = 30 * time.Second
	tlsAlertHandshakeFailure tls.AlertError = 40
	tlsAlertInternalError    tls.AlertError = 80
)

var logURLPattern = regexp.MustCompile(`(?i)https?://[^\s"'<>]+`)

func (o *Options) applyDefaults() {
	if o.StartSegments <= 0 {
		o.StartSegments = defaultStartSegments
	}
	if o.Prefetch <= 0 {
		o.Prefetch = defaultPrefetch
	}
	if o.MaxSegmentBytes <= 0 {
		o.MaxSegmentBytes = defaultMaxSegmentBytes
	}
	if o.Gate == nil {
		o.Gate = newByteGate(defaultInflightBytes)
	}
	if o.DownloadPool == nil {
		o.DownloadPool = make(chan struct{}, downloadSlots(o.Gate.capacity(), o.MaxSegmentBytes))
	}
	if o.InitPool == nil {
		o.InitPool = make(chan struct{}, 1)
	}
	if o.DecryptPool == nil {
		if o.DecryptWorkers <= 0 {
			o.DecryptWorkers = decryptSlots(o.Gate.capacity(), o.MaxSegmentBytes)
		}
		o.DecryptPool = make(chan struct{}, o.DecryptWorkers)
	}
	if o.ReanchorAfter == 0 {
		o.ReanchorAfter = defaultReanchorAfter
	}
	if o.RenditionIdle == 0 {
		o.RenditionIdle = defaultRenditionIdle
	}
	if o.ManifestRetries == 0 {
		o.ManifestRetries = manifestFetchRetries
	}
	if o.PrimaryTrackHold <= 0 {
		o.PrimaryTrackHold = defaultPrimaryTrackHold
	}
	if o.StallTimeout == 0 {
		o.StallTimeout = defaultStallTimeout
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.LLHLS && o.PartTarget <= 0 {
		o.PartTarget = 500 * time.Millisecond
	}
}

type trackState struct {
	name     string
	rep      mpd.Representation
	init     *cmaf.Init
	initHash [sha256.Size]byte

	nextSeq          uint64
	nextMSN          uint64
	nextPartSequence uint64

	lastTime             uint64
	hasLast              bool
	maxSeenTime          uint64
	hasMaxSeen           bool
	reanchoredFrozenTime uint64
	hasReanchoredFrozen  bool
	noProgressReanchor   bool

	expectedDTS uint64
	hasExpected bool

	forceDiscontinuity bool
	lastProgress       time.Time
	lastHeld           time.Time
	lastReanchorAt     time.Time
	idle               bool

	lastWanted atomic.Int64

	readyMillis atomic.Int64

	segBytes atomic.Int64
}

func newTrackState(name string, rep mpd.Representation, init *cmaf.Init, now time.Time) *trackState {
	ts := &trackState{
		name: name, rep: rep, init: init, initHash: sha256.Sum256(init.Clear),
		nextSeq: 1, nextPartSequence: 1, lastProgress: now,
	}
	ts.lastWanted.Store(now.UnixNano())
	ts.readyMillis.Store(-1)
	return ts
}

func declaredSize(bandwidth int, seconds float64) int64 {
	if bandwidth <= 0 || seconds <= 0 {
		return initialSegmentEstimate
	}
	bytesPerSecond := int64(bandwidth) / 8
	if seconds >= float64(maxInt64)/float64(bytesPerSecond) {
		return maxInt64
	}
	n := int64(float64(bytesPerSecond) * seconds)
	if n < initialSegmentEstimate {
		return initialSegmentEstimate
	}
	return n
}

func segmentWorkingSet(n int64) int64 {
	return addBytes(n, n)
}

func addBytes(a, b int64) int64 {
	if a > maxInt64-b {
		return maxInt64
	}
	return a + b
}

const maxInt64 = int64(^uint64(0) >> 1)

func (ts *trackState) observe(size int) {
	if size > 0 {
		ts.segBytes.Store(int64(size))
	}
}

type Native struct {
	opts        Options
	now         func() time.Time
	sourceNow   func() time.Time
	clockOffset time.Duration
	log         *slog.Logger

	pub      *hls.Publisher
	plan     Plan
	packMode string
	gate     *byteGate
	download chan struct{}
	decrypt  chan struct{}
	fetchCap time.Duration

	budgetObserved func(string, int64)
	stagePrepare   func() error

	keysMu        sync.Mutex
	keys          atomic.Pointer[cmaf.KeySet]
	dynamicKeys   atomic.Int32
	authMu        sync.Mutex
	lastAuthAt    time.Time
	authRefreshes atomic.Uint64
	entryMu       sync.RWMutex
	entryURL      string

	manifestFetchMS int64
	clockSyncMS     int64
	keyResolveMS    int64
	initParseMS     int64
	firstSegmentMS  int64
	firstPlayableMS int64
	lastManifestErr atomic.Pointer[string]

	refresh string

	epoch time.Time

	lastManifestOK time.Time

	forceResolve atomic.Bool

	video  *trackState
	videos []*trackState

	audios []*trackState
	texts  []*trackState

	allTracks   []*trackState
	trackByName map[string]*trackState

	cancel      context.CancelFunc
	done        chan struct{}
	mu          sync.Mutex
	err         error
	intentional bool

	segmentsPublished atomic.Uint64
	segmentsFetched   atomic.Uint64
	segmentFetchErrs  atomic.Uint64
	manifestRefreshes atomic.Uint64
	manifestErrs      atomic.Uint64
	discontinuities   atomic.Uint64
	reanchors         atomic.Uint64
	reresolves        atomic.Uint64
	trackHolds        atomic.Uint64
	keyMismatches     atomic.Uint64
	decryptNanos      atomic.Int64
	partsPublished    atomic.Uint64
}

func (n *Native) Stats() Stats {
	bytes, items := n.pub.CacheUsage()
	frontier := n.pub.Frontier()
	lastErr := ""
	if p := n.lastManifestErr.Load(); p != nil {
		lastErr = *p
	}
	return Stats{
		VideoTracks:        len(n.videos),
		AudioTracks:        len(n.audios),
		TextTracks:         len(n.texts),
		ClockOffsetSeconds: n.clockOffset.Seconds(),
		SegmentsPublished:  n.segmentsPublished.Load(),
		PartsPublished:     n.partsPublished.Load(),
		SegmentsFetched:    n.segmentsFetched.Load(),
		SegmentFetchErrs:   n.segmentFetchErrs.Load(),
		ManifestRefreshes:  n.manifestRefreshes.Load(),
		ManifestErrs:       n.manifestErrs.Load(),
		Discontinuities:    n.discontinuities.Load(),
		Reanchors:          n.reanchors.Load(),
		Reresolves:         n.reresolves.Load(),
		TrackHolds:         n.trackHolds.Load(),
		KeyMismatches:      n.keyMismatches.Load(),
		DecryptSeconds:     time.Duration(n.decryptNanos.Load()).Seconds(),
		CacheBytes:         bytes,
		CacheItems:         items,
		VideoFrontier:      frontier[trackVideo],
		AudioFrontier:      frontier[trackAudio],
		ManifestFetchMS:    n.manifestFetchMS,
		ClockSyncMS:        n.clockSyncMS,
		KeyResolveMS:       n.keyResolveMS,
		InitParseMS:        n.initParseMS,
		FirstSegmentMS:     n.firstSegmentMS,
		FirstPlayableMS:    n.firstPlayableMS,
		DynamicKeys:        int(n.dynamicKeys.Load()),
		AuthRefreshes:      n.authRefreshes.Load(),
		LastManifestError:  lastErr,
	}
}

func (n *Native) currentKeys() cmaf.KeySet {
	if p := n.keys.Load(); p != nil {
		return *p
	}
	return n.opts.Keys
}

func (n *Native) currentEntryURL() string {
	n.entryMu.RLock()
	u := n.entryURL
	n.entryMu.RUnlock()
	if u != "" {
		return u
	}
	return n.opts.ManifestURL
}

func (n *Native) mergeResolvedKeys(pairs []config.KeyPair) error {
	if len(pairs) == 0 {
		return nil
	}
	addMap := make(map[string]string, len(pairs))
	for _, p := range pairs {
		addMap[p.KID] = p.Key
	}
	parsed, err := cmaf.NewKeySet(addMap)
	if err != nil {
		return err
	}
	n.keysMu.Lock()
	defer n.keysMu.Unlock()
	cur := n.currentKeys()
	merged := make(cmaf.KeySet, len(cur)+len(parsed))
	maps.Copy(merged, cur)
	added := 0
	for k, v := range parsed {
		if _, exists := merged[k]; !exists {
			added++
		}
		merged[k] = v
	}
	n.keys.Store(&merged)
	if added > 0 {
		n.dynamicKeys.Add(int32(added))
	}
	return nil
}

func (n *Native) ensureKIDs(ctx context.Context, kids []string, protections []mpd.ProtectionInfo) error {
	cur := n.currentKeys()
	var missing []string
	for _, kid := range kids {
		nk := config.NormalizeKID(kid)
		if nk == "" {
			continue
		}
		if _, ok := cur[nk]; !ok {
			missing = append(missing, nk)
		}
	}
	if len(missing) == 0 || n.opts.ResolveKeys == nil {
		return nil
	}
	pairs, err := n.opts.ResolveKeys(ctx, n.currentEntryURL(), missing, protections)
	if err != nil {
		return WrapStageError(StageKeyResolve, err)
	}
	return n.mergeResolvedKeys(pairs)
}

func (n *Native) refreshUpstreamAuth(ctx context.Context) (bool, error) {
	if n.opts.RefreshSource == nil {
		return false, nil
	}
	n.authMu.Lock()
	defer n.authMu.Unlock()
	now := n.now()
	if !n.lastAuthAt.IsZero() && now.Sub(n.lastAuthAt) < time.Second {
		return true, nil
	}
	auth, err := n.opts.RefreshSource(ctx, "auth_rejected")
	if err != nil {
		return false, WrapStageError(StageSourceResolve, err)
	}
	n.lastAuthAt = n.now()
	n.authRefreshes.Add(1)
	if auth.SourceURL != "" {
		n.entryMu.Lock()
		n.entryURL = auth.SourceURL
		n.entryMu.Unlock()
	}
	if updater, ok := n.opts.Fetcher.(CredUpdater); ok {
		updater.UpdateCredentials(n.currentEntryURL(), auth.UserAgent, auth.Headers)
	}
	return true, nil
}

type FallbackError struct {
	Reason  string
	Allowed bool
	Err     error
}

func (e *FallbackError) Error() string {
	return fmt.Sprintf("native unsupported (%s): %v", e.Reason, e.Err)
}
func (e *FallbackError) Unwrap() error { return e.Err }

func StartNative(ctx context.Context, opts Options) (*Native, error) {
	if opts.Fetcher == nil {
		return nil, errors.New("packager: no fetcher")
	}
	opts.applyDefaults()
	totalStart := time.Now()

	tManifest := time.Now()
	pres, err := fetchManifest(ctx, opts, opts.ManifestURL)
	if err != nil && apperr.IsAuthRejected(err) && opts.RefreshSource != nil {
		auth, rErr := opts.RefreshSource(ctx, "auth_rejected")
		if rErr != nil {
			return nil, WrapStageError(StageSourceResolve, rErr)
		}
		if auth.SourceURL != "" {
			opts.ManifestURL = auth.SourceURL
		}
		if updater, ok := opts.Fetcher.(CredUpdater); ok {
			updater.UpdateCredentials(opts.ManifestURL, auth.UserAgent, auth.Headers)
		}
		pres, err = fetchManifest(ctx, opts, opts.ManifestURL)
	}
	manifestFetchMS := time.Since(tManifest).Milliseconds()
	if err != nil {
		var fb *FallbackError
		if errors.As(err, &fb) {
			return nil, WrapStageError(StageManifestParse, err)
		}
		return nil, WrapStageError(StageManifestFetch, err)
	}
	if len(opts.Selection.Audio.PreferredLanguages) == 0 {
		opts.Selection.Audio.PreferredLanguages = append([]string(nil), opts.PreferredAudioLanguages...)
	}

	var keyResolveDur time.Duration
	var resolvedDynamicCount int32
	activeKeys := make(cmaf.KeySet, len(opts.Keys))
	maps.Copy(activeKeys, opts.Keys)

	manifestKIDs, protections := pres.CollectProtections()
	if opts.ResolveKeys != nil && len(manifestKIDs) > 0 {
		var missing []string
		for _, kid := range manifestKIDs {
			if _, ok := activeKeys[kid]; !ok {
				missing = append(missing, kid)
			}
		}
		if len(missing) > 0 {
			tKey := time.Now()
			pairs, kErr := opts.ResolveKeys(ctx, opts.ManifestURL, missing, protections)
			keyResolveDur += time.Since(tKey)
			if kErr != nil {
				return nil, WrapStageError(StageKeyResolve, kErr)
			}
			if err := mergePairsIntoKeySet(activeKeys, pairs, &resolvedDynamicCount); err != nil {
				return nil, WrapStageError(StageKeyResolve, err)
			}
		}
	}

	plan, err := PlanFromManifestWithSelection(pres, opts.PreferHeight, opts.Selection)
	if err != nil {
		return nil, WrapStageError(StageManifestParse, err)
	}
	if !plan.Native() {
		return nil, &FallbackError{Reason: plan.Reason, Allowed: plan.FallbackAllowed,
			Err: errors.New("manifest is outside the native support matrix")}
	}
	tClock := time.Now()
	clockOffset, clockSource, clockErr := resolveClockOffset(ctx, pres.UTCTimings, opts.Fetcher, opts.Now, pres.BaseURL)
	clockSyncMS := time.Since(tClock).Milliseconds()
	if clockErr != nil {
		opts.Log.Warn("DASH UTC timing failed; using the local clock", "err", clockErr)
	}
	sourceNow := opts.Now
	if clockSource != "" {
		sourceNow = func() time.Time { return opts.Now().Add(clockOffset) }
		opts.Log.Info("DASH clock synchronized", "source", clockSource, "offset_ms", clockOffset.Milliseconds())
	}

	if !acquireSlot(ctx, opts.InitPool) {
		return nil, ctx.Err()
	}
	initSlotHeld := true
	defer func() {
		if initSlotHeld {
			<-opts.InitPool
		}
	}()

	tInit := time.Now()
	videoInits, audioInits, textInits, initReservations, err := fetchInits(ctx, opts, plan)
	initParseMS := time.Since(tInit).Milliseconds()
	if err != nil {
		return nil, WrapStageError(StageInitFetch, err)
	}
	defer releaseReservations(initReservations)
	videoTracks := make([]cmaf.Track, len(videoInits))
	for i, init := range videoInits {
		videoTracks[i] = init.Track
	}
	audioTracks := make([]cmaf.Track, len(audioInits))
	for i, init := range audioInits {
		audioTracks[i] = init.Track
	}
	textTracks := make([]cmaf.Track, len(textInits))
	for i, init := range textInits {
		textTracks[i] = init.Track
	}
	if opts.ResolveKeys != nil {
		var missingInitKIDs []string
		seenMissing := make(map[string]struct{})
		for _, list := range [][]cmaf.Track{videoTracks, audioTracks, textTracks} {
			for _, tr := range list {
				if !tr.Encrypted || tr.KID == "" {
					continue
				}
				if _, ok := activeKeys[tr.KID]; !ok {
					if _, seen := seenMissing[tr.KID]; !seen {
						seenMissing[tr.KID] = struct{}{}
						missingInitKIDs = append(missingInitKIDs, tr.KID)
					}
				}
			}
		}
		if len(missingInitKIDs) > 0 {
			tKey := time.Now()
			pairs, kErr := opts.ResolveKeys(ctx, opts.ManifestURL, missingInitKIDs, protections)
			keyResolveDur += time.Since(tKey)
			if kErr != nil {
				return nil, WrapStageError(StageKeyResolve, kErr)
			}
			if err := mergePairsIntoKeySet(activeKeys, pairs, &resolvedDynamicCount); err != nil {
				return nil, WrapStageError(StageKeyResolve, err)
			}
		}
	}
	opts.Keys = activeKeys
	if err := VerifyTrackSet(&plan, videoTracks, audioTracks, textTracks, activeKeys); err != nil {
		return nil, &FallbackError{Reason: plan.Reason, Allowed: plan.FallbackAllowed, Err: err}
	}
	if len(plan.SkippedAudios) > 0 {
		opts.Log.Warn("audio renditions left out of the publication",
			"skipped", plan.SkippedAudios, "carried", len(plan.Audios))
	}
	if len(plan.SkippedText) > 0 {
		opts.Log.Warn("text renditions left out of the publication", "skipped", plan.SkippedText)
	}
	if len(plan.UnknownEssential) > 0 {
		opts.Log.Warn("carrying a representation with an essential property we do not act on",
			"schemes", plan.UnknownEssential)
	}
	maxSegmentDuration, err := publicationMaxSegmentDuration(pres, plan)
	if err != nil {
		return nil, noFallback(plan, err)
	}

	pub, err := hls.New(hls.Config{
		Dir:                opts.Dir,
		PlaylistSize:       opts.PlaylistSize,
		Grace:              opts.Grace,
		Static:             !pres.Dynamic,
		LLHLS:              opts.LLHLS,
		PartTarget:         opts.PartTarget,
		MaxSegmentDuration: maxSegmentDuration,
		Now:                opts.Now,
	})
	if err != nil {
		return nil, noFallback(plan, err)
	}

	fetchCap := time.Duration(0)
	if pres.Dynamic && opts.SegmentFetchCap >= 0 {
		fetchCap = opts.SegmentFetchCap
		if fetchCap == 0 {
			fetchCap = max(2*maxSegmentDuration, 20*time.Second)
		}
	}

	now := opts.Now()
	n := &Native{
		opts:            opts,
		now:             opts.Now,
		sourceNow:       sourceNow,
		clockOffset:     clockOffset,
		log:             opts.Log,
		pub:             pub,
		plan:            plan,
		packMode:        packMode(pres, plan),
		gate:            opts.Gate,
		download:        opts.DownloadPool,
		decrypt:         opts.DecryptPool,
		fetchCap:        fetchCap,
		entryURL:        opts.ManifestURL,
		manifestFetchMS: manifestFetchMS,
		clockSyncMS:     clockSyncMS,
		keyResolveMS:    keyResolveDur.Milliseconds(),
		initParseMS:     initParseMS,
		refresh:         pres.Refresh,
		done:            make(chan struct{}),
		epoch:           presentationEpoch(pres),
		lastManifestOK:  now,
	}
	initialKeyCopy := make(cmaf.KeySet, len(activeKeys))
	maps.Copy(initialKeyCopy, activeKeys)
	n.keys.Store(&initialKeyCopy)
	n.dynamicKeys.Store(resolvedDynamicCount)
	taken := map[string]struct{}{}
	for i, rep := range plan.Videos {
		name := videoTrackName(i, rep, plan.Video, taken)
		taken[name] = struct{}{}
		track := newTrackState(name, rep, videoInits[i], now)
		n.videos = append(n.videos, track)
		if rep.ID == plan.Video.ID {
			n.video = track
		}
	}
	for i, rep := range plan.Audios {
		name := audioTrackName(i, rep, taken)
		taken[name] = struct{}{}
		n.audios = append(n.audios, newTrackState(name, rep, audioInits[i], now))
	}
	for i, rep := range plan.Texts {
		name := subtitleTrackName(i, rep, taken)
		taken[name] = struct{}{}
		n.texts = append(n.texts, newTrackState(name, rep, textInits[i], now))
	}
	totalTracks := len(n.videos) + len(n.audios) + len(n.texts)
	n.allTracks = make([]*trackState, 0, totalTracks)
	n.allTracks = append(n.allTracks, n.videos...)
	n.allTracks = append(n.allTracks, n.audios...)
	n.allTracks = append(n.allTracks, n.texts...)
	n.trackByName = make(map[string]*trackState, totalTracks)
	for _, ts := range n.allTracks {
		n.trackByName[ts.name] = ts
	}
	if err := n.registerTracks(); err != nil {
		return nil, noFallback(plan, err)
	}
	for _, track := range n.tracks() {
		track.init.Clear = nil
	}
	releaseReservations(initReservations)
	<-opts.InitPool
	initSlotHeld = false

	runCtx, cancel := context.WithCancel(context.Background())
	n.cancel = cancel

	tFirstSeg := time.Now()
	if err := n.publishFirst(ctx, pres); err != nil {
		cancel()
		return nil, WrapStageError(StageFirstSegment, noFallback(plan, err))
	}
	n.firstSegmentMS = time.Since(tFirstSeg).Milliseconds()
	n.firstPlayableMS = opts.SourceResolveMS + time.Since(totalStart).Milliseconds()

	for _, ts := range n.tracks() {
		ts.lastProgress = n.now()
	}
	go n.run(runCtx, pres)
	return n, nil
}

func mergePairsIntoKeySet(dst cmaf.KeySet, pairs []config.KeyPair, added *int32) error {
	if len(pairs) == 0 {
		return nil
	}
	m := make(map[string]string, len(pairs))
	for _, p := range pairs {
		m[p.KID] = p.Key
	}
	parsed, err := cmaf.NewKeySet(m)
	if err != nil {
		return err
	}
	for k, v := range parsed {
		if _, exists := dst[k]; !exists && added != nil {
			*added++
		}
		dst[k] = v
	}
	return nil
}

func fetchManifest(ctx context.Context, opts Options, manifestURL string) (*mpd.Presentation, error) {
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pres, err := fetchManifestOnce(ctx, opts, manifestURL)
		if err == nil {
			return pres, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if attempt >= max(opts.ManifestRetries, 0) || !transientManifestFetchError(err) {
			return nil, err
		}
		retryDelay := opts.manifestRetryDelay
		if retryDelay <= 0 {
			retryDelay = manifestRetryDelay
		}
		timer := time.NewTimer(retryDelay << attempt)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		}
	}
}

func transientManifestFetchError(err error) bool {
	var fallback *FallbackError
	if errors.As(err, &fallback) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	switch apperr.UpstreamStatusOf(err) {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return dnsErr.IsTimeout || dnsErr.IsTemporary
	}
	var certificateErr *tls.CertificateVerificationError
	if errors.As(err, &certificateErr) {
		return false
	}
	var alertErr tls.AlertError
	if errors.As(err, &alertErr) {
		return alertErr == tlsAlertInternalError || alertErr == tlsAlertHandshakeFailure
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		if opErr.Op == "proxyconnect" {
			return transientManifestFetchError(opErr.Err)
		}
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout() ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

func publicationMaxSegmentDuration(pres *mpd.Presentation, plan Plan) (time.Duration, error) {
	if pres.Dynamic {
		return pres.MaxSegmentDuration, nil
	}
	maximum := pres.MaxSegmentDuration
	representations := append([]mpd.Representation(nil), plan.Videos...)
	if len(representations) == 0 && plan.Video.ID != "" {
		representations = append(representations, plan.Video)
	}
	representations = append(representations, plan.Audios...)
	representations = append(representations, plan.Texts...)
	for _, rep := range representations {
		durations := []uint64{rep.Addressing.Duration}
		if rep.Addressing.Mode == mpd.AddressingTemplateTimeline {
			durations = make([]uint64, 0, len(rep.Addressing.Timeline))
			for _, entry := range rep.Addressing.Timeline {
				durations = append(durations, entry.Duration)
			}
		}
		for _, ticks := range durations {
			duration, ok := ticksDuration(ticks, rep.Addressing.Timescale)
			if !ok {
				return 0, fmt.Errorf("segment duration is outside the supported range on %s", rep.ID)
			}
			if duration > maximum {
				maximum = duration
			}
		}
	}
	return maximum, nil
}

func noFallback(plan Plan, err error) error {
	if err == nil || plan.FallbackAllowed {
		return err
	}
	var fb *FallbackError
	if errors.As(err, &fb) {
		return &FallbackError{Reason: fb.Reason, Allowed: false, Err: fb.Err}
	}
	return &FallbackError{Reason: ReasonMultiKIDNoFall, Allowed: false, Err: err}
}

func fetchManifestOnce(ctx context.Context, opts Options, url string) (*mpd.Presentation, error) {
	raw, finalURL, reservation, err := fetchManifestBytes(ctx, opts, url)
	if err != nil {
		return nil, fmt.Errorf("fetch manifest: %w", err)
	}
	defer reservation.release()
	pres, err := mpd.Parse(raw, finalURL)
	if err != nil {
		return nil, &FallbackError{Reason: ReasonAddressing, Allowed: true, Err: err}
	}
	pres.Refresh = refreshURL(pres, finalURL)
	return pres, nil
}

func fetchManifestBytes(ctx context.Context, opts Options, url string) ([]byte, string, *byteReservation, error) {
	if !acquireSlot(ctx, opts.DownloadPool) {
		return nil, "", nil, ctx.Err()
	}
	reservation, err := opts.Gate.acquire(ctx, 1)
	if err != nil {
		<-opts.DownloadPool
		return nil, "", nil, err
	}
	reservation.onRelease = func() { <-opts.DownloadPool }

	var raw []byte
	var finalURL string
	if fetcher, ok := opts.Fetcher.(manifestReservedFetcher); ok {
		raw, finalURL, err = fetcher.FetchManifestReserved(ctx, url, func(liveBytes int64) error {
			if !reservation.resizeContext(ctx, liveBytes) {
				return errors.New("manifest memory budget exhausted")
			}
			return nil
		})
	} else {
		if !reservation.resizeContext(ctx, opts.MaxSegmentBytes) {
			reservation.release()
			return nil, "", nil, errors.New("manifest memory budget exhausted")
		}
		raw, finalURL, err = opts.Fetcher.Fetch(ctx, url)
	}
	if err != nil {
		reservation.release()
		return nil, "", nil, err
	}
	if int64(len(raw)) > opts.MaxSegmentBytes || int64(cap(raw)) > downloadWorkingSet(opts.MaxSegmentBytes) {
		reservation.release()
		return nil, "", nil, errors.New("upstream response too large")
	}
	if !reservation.resizeContext(ctx, int64(cap(raw))) {
		reservation.release()
		return nil, "", nil, errors.New("manifest memory budget exhausted")
	}
	return raw, finalURL, reservation, nil
}

func refreshURL(pres *mpd.Presentation, finalURL string) string {
	if pres.Location != "" {
		return pres.Location
	}
	return finalURL
}

func fetchInits(ctx context.Context, opts Options, plan Plan) ([]*cmaf.Init, []*cmaf.Init, []*cmaf.Init, []*byteReservation, error) {
	reps := append([]mpd.Representation(nil), plan.Videos...)
	reps = append(reps, plan.Audios...)
	reps = append(reps, plan.Texts...)
	inits := make([]*cmaf.Init, len(reps))
	reservations := make([]*byteReservation, len(reps))
	errs := make([]error, len(reps))
	limit := initByteLimit(opts, len(reps))

	jobs := make(chan int)
	var wg sync.WaitGroup
	workers := min(2, len(reps))
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				inits[i], reservations[i], errs[i] = loadInit(ctx, opts, reps[i], limit)
			}
		}()
	}
	for i := range reps {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		releaseReservations(reservations)
		return nil, nil, nil, nil, err
	}

	videoEnd := len(plan.Videos)
	audioEnd := videoEnd + len(plan.Audios)
	for _, init := range inits[:videoEnd] {
		if init.Track.Kind != cmaf.KindVideo {
			releaseReservations(reservations)
			return nil, nil, nil, nil, mismatchedInit()
		}
	}
	for _, init := range inits[videoEnd:audioEnd] {
		if init.Track.Kind != cmaf.KindAudio {
			releaseReservations(reservations)
			return nil, nil, nil, nil, mismatchedInit()
		}
	}
	for _, init := range inits[audioEnd:] {
		if init.Track.Kind != cmaf.KindText {
			releaseReservations(reservations)
			return nil, nil, nil, nil, mismatchedInit()
		}
	}
	return inits[:videoEnd], inits[videoEnd:audioEnd], inits[audioEnd:], reservations, nil
}

func initByteLimit(opts Options, count int) int64 {
	limit := min(opts.MaxSegmentBytes, int64(defaultMaxInitBytes))
	if count > 0 {
		limit = min(limit, opts.Gate.capacity()/int64(count+2))
	}
	return max(limit, 1)
}

func releaseReservations(reservations []*byteReservation) {
	for _, reservation := range reservations {
		if reservation != nil {
			reservation.release()
		}
	}
}

func mismatchedInit() error {
	return &FallbackError{Reason: cmaf.ReasonSampleEntry, Allowed: true,
		Err: errors.New("init segments do not match the manifest content types")}
}

func loadInit(ctx context.Context, opts Options, rep mpd.Representation, limit int64) (*cmaf.Init, *byteReservation, error) {
	if rep.Addressing.InitURL == "" {
		return nil, nil, &FallbackError{Reason: ReasonAddressing, Allowed: true,
			Err: fmt.Errorf("representation %s has no initialization segment", rep.ID)}
	}
	raw, _, reservation, err := fetchBounded(ctx, opts.Fetcher, opts.Gate, opts.DownloadPool,
		limit, rep.Addressing.InitURL)
	if err != nil {
		return nil, nil, fmt.Errorf("fetch init %s: %w", rep.ID, err)
	}
	reservation.releaseCallback()
	if !reservation.resizeContext(ctx, addBytes(int64(cap(raw)), limit)) {
		reservation.release()
		return nil, nil, fmt.Errorf("parse init %s: init memory budget exhausted", rep.ID)
	}
	init, err := cmaf.ParseInit(raw)
	if err != nil {
		reservation.release()
		if u, ok := cmaf.Unsupported(err); ok {
			return nil, nil, &FallbackError{Reason: u.Reason, Allowed: true, Err: err}
		}
		return nil, nil, fmt.Errorf("parse init %s: %w", rep.ID, err)
	}
	if int64(len(init.Clear)) > limit {
		reservation.release()
		return nil, nil, fmt.Errorf("parse init %s: clear init is too large", rep.ID)
	}
	clearBytes := int64(cap(init.Clear))
	if !reservation.resizeContext(ctx, addBytes(int64(cap(raw)), clearBytes)) {
		reservation.release()
		return nil, nil, fmt.Errorf("parse init %s: init memory budget exhausted", rep.ID)
	}
	if cap(init.Clear) != len(init.Clear) {
		peak := addBytes(addBytes(int64(cap(raw)), clearBytes), int64(len(init.Clear)))
		if !reservation.resizeContext(ctx, peak) {
			reservation.release()
			return nil, nil, fmt.Errorf("parse init %s: init memory budget exhausted", rep.ID)
		}
		exact := make([]byte, len(init.Clear))
		copy(exact, init.Clear)
		init.Clear = exact
	}
	reservation.shrink(int64(cap(init.Clear)))
	return init, reservation, nil
}

func (n *Native) registerTracks() error {
	for _, ts := range n.videos {
		if err := n.pub.AddTrack(hls.Track{
			Name:      ts.name,
			Kind:      hls.KindVideo,
			Codec:     ts.init.Track.Codec,
			Bandwidth: ts.rep.Bandwidth,
			Width:     ts.rep.Width,
			Height:    ts.rep.Height,
			FrameRate: frameRateValue(ts.rep.FrameRate),
		}); err != nil {
			return err
		}
	}
	languages := make([]string, len(n.audios))
	for i, ts := range n.audios {
		languages[i] = ts.rep.Lang
	}
	preferred := preferredAudioIndex(languages, n.opts.PreferredAudioLanguages)
	for i, ts := range n.audios {
		isDefault := n.plan.DefaultAudioKey != "" && trackIdentity(ts.rep) == n.plan.DefaultAudioKey
		if n.plan.DefaultAudioKey == "" {
			isDefault = i == preferred
		}
		if err := n.pub.AddTrack(hls.Track{
			Name:      ts.name,
			Kind:      hls.KindAudio,
			Codec:     ts.init.Track.Codec,
			Bandwidth: ts.rep.Bandwidth,
			Channels:  ts.rep.AudioChannels,
			Lang:      ts.rep.Lang,
			Label:     audioLabel(ts.rep),
			Default:   isDefault,
		}); err != nil {
			return err
		}
	}
	for _, ts := range n.texts {
		language := subtitle.NormalizeLanguage(ts.rep.Lang)
		if err := n.pub.AddTrack(hls.Track{
			Name: ts.name, Kind: hls.KindSubtitle,
			Lang: language.Tag, Label: language.Name,
			Default: n.plan.DefaultTextKey != "" && trackIdentity(ts.rep) == n.plan.DefaultTextKey,
			Forced:  hasRole(ts.rep, "forced"),
		}); err != nil {
			return err
		}
	}
	for _, ts := range n.tracks() {
		if ts.init.Track.Kind == cmaf.KindText {
			continue
		}
		if err := n.pub.PublishInit(ts.name, ts.init.Clear); err != nil {
			return err
		}
	}
	return nil
}

func (n *Native) tracks() []*trackState {
	if len(n.allTracks) > 0 {
		return n.allTracks
	}
	tracks := make([]*trackState, 0, len(n.videos)+len(n.audios)+len(n.texts))
	tracks = append(tracks, n.videos...)
	tracks = append(tracks, n.audios...)
	return append(tracks, n.texts...)
}

func audioLabel(rep mpd.Representation) string {
	if rep.Lang != "" {
		return rep.Lang
	}
	return rep.ID
}

func (n *Native) publishFirst(ctx context.Context, pres *mpd.Presentation) error {
	tracks := append([]*trackState(nil), n.videos...)
	tracks = append(tracks, n.audios...)
	errs := make([]error, len(tracks))
	var wg sync.WaitGroup
	for i, ts := range tracks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			segs, err := pres.AvailableSegments(0, ts.rep, n.sourceNow())
			if err != nil {
				errs[i] = err
				return
			}
			if len(segs) == 0 {
				errs[i] = &FallbackError{Reason: ReasonAddressing, Allowed: true,
					Err: fmt.Errorf("no segment is available yet for %s", ts.rep.ID)}
				return
			}
			errs[i] = n.publishSegments(ctx, ts, n.startWindow(pres, segs))
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (n *Native) startWindow(pres *mpd.Presentation, segs []mpd.Segment) []mpd.Segment {
	if !pres.Dynamic {
		if len(segs) > n.opts.StartSegments {
			return segs[:n.opts.StartSegments]
		}
		return segs
	}
	if len(segs) > n.opts.StartSegments {
		return segs[len(segs)-n.opts.StartSegments:]
	}
	return segs
}

type pipelineSlot struct {
	seg  mpd.Segment
	done chan prepared
}

type prepared struct {
	staged   string
	dur      float64
	baseTime uint64
	duration uint64
	events   []cmaf.EventMessage
	parts    []preparedPart
	err      error
}

type preparedPart struct {
	staged         string
	duration       float64
	independent    bool
	sequenceOffset int64
}

func (n *Native) publishSegments(ctx context.Context, ts *trackState, segs []mpd.Segment) error {
	if len(segs) == 0 {
		return nil
	}
	pipelineCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	window := n.opts.Prefetch
	if window > len(segs) {
		window = len(segs)
	}
	slots := make([]pipelineSlot, 0, window)
	next := 0
	start := func() {
		slot := pipelineSlot{seg: segs[next], done: make(chan prepared, 1)}
		next++
		slots = append(slots, slot)
		go func() { slot.done <- n.prepare(pipelineCtx, ts, slot.seg) }()
	}
	for len(slots) < window {
		start()
	}

	for len(slots) > 0 {
		slot := slots[0]
		result := <-slot.done
		if result.err == nil {
			result.err = n.commit(ts, slot.seg, result)
		}
		if result.err != nil {
			cancel()
			n.discardPrepared(result)
			for _, pending := range slots[1:] {
				n.discardPrepared(<-pending.done)
			}
			return result.err
		}
		slots = slots[1:]
		if next < len(segs) {
			start()
		}
	}
	return nil
}

func (n *Native) discardPrepared(result prepared) {
	n.pub.Discard(result.staged)
	for _, part := range result.parts {
		n.pub.Discard(part.staged)
	}
}

func presentationEpoch(pres *mpd.Presentation) time.Time {
	if !pres.Dynamic || pres.AvailabilityStartTime.IsZero() || len(pres.Periods) == 0 {
		return time.Time{}
	}
	return pres.AvailabilityStartTime.Add(pres.Periods[0].Start)
}

func (n *Native) segmentTime(ts *trackState, seg mpd.Segment) time.Time {
	addr := ts.rep.Addressing
	if n.epoch.IsZero() || addr.Timescale == 0 || seg.Time < addr.PresentationTimeOffset {
		return time.Time{}
	}
	elapsed, ok := ticksDuration(seg.Time-addr.PresentationTimeOffset, addr.Timescale)
	if !ok {
		return time.Time{}
	}
	return n.epoch.Add(elapsed)
}

func (n *Native) commit(ts *trackState, seg mpd.Segment, p prepared) error {
	readyTicks, ok := addUint64(seg.Time, seg.Duration)
	if !ok {
		return fmt.Errorf("segment media time overflows on %s", ts.rep.ID)
	}
	readyMillis, ok := millis(readyTicks, ts.rep.Addressing.Timescale)
	if !ok {
		return fmt.Errorf("segment media time is outside the supported range on %s", ts.rep.ID)
	}
	expectedDTS, ok := addUint64(p.baseTime, p.duration)
	if !ok {
		return fmt.Errorf("decoded media time overflows on %s", ts.rep.ID)
	}

	discontinuity := ts.forceDiscontinuity
	if ts.hasExpected && !continuous(ts.expectedDTS, p.baseTime, ts.init.Track.Timescale) {
		discontinuity = true
		n.log.Info("timeline discontinuity",
			"track", ts.name, "expected_dts", ts.expectedDTS, "got_dts", p.baseTime)
	}

	for index, part := range p.parts {
		if ts.nextPartSequence > math.MaxUint32 {
			return fmt.Errorf("LL-HLS part sequence exhausted on %s", ts.rep.ID)
		}
		if err := rewriteStagedPartSequence(part.staged, part.sequenceOffset, uint32(ts.nextPartSequence)); err != nil {
			return fmt.Errorf("number LL-HLS part on %s: %w", ts.rep.ID, err)
		}
		if err := n.pub.PublishPartStaged(hls.PartPublication{
			Track: ts.name, MSN: ts.nextMSN, Part: uint64(index),
			Duration: part.duration, Independent: part.independent,
		}, part.staged); err != nil {
			return err
		}
		ts.nextPartSequence++
		n.partsPublished.Add(1)
	}
	pub := hls.Publication{
		Track:         ts.name,
		Seq:           ts.nextSeq,
		Duration:      p.dur,
		At:            n.segmentTime(ts, seg),
		Discontinuity: discontinuity,
		DateRanges:    n.dateRanges(ts, seg, p),
	}
	if err := n.pub.PublishStaged(pub, p.staged); err != nil {
		return err
	}
	ts.nextMSN++
	n.segmentsPublished.Add(1)
	if discontinuity {
		n.discontinuities.Add(1)
	}

	ts.nextSeq++
	ts.lastTime = seg.Time
	ts.hasLast = true
	advanced := !ts.hasMaxSeen || seg.Time > ts.maxSeenTime
	if advanced {
		ts.maxSeenTime = seg.Time
		ts.hasMaxSeen = true
		ts.hasReanchoredFrozen = false
	}
	ts.expectedDTS = expectedDTS
	ts.hasExpected = true
	ts.forceDiscontinuity = false
	if advanced || !ts.noProgressReanchor {
		ts.lastProgress = n.now()
	}
	ts.readyMillis.Store(readyMillis)
	return nil
}

func rewriteStagedPartSequence(path string, sequenceOffset int64, sequence uint32) error {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if sequenceOffset > 0 {
		var encoded [4]byte
		binary.BigEndian.PutUint32(encoded[:], sequence)
		if _, err := file.WriteAt(encoded[:], sequenceOffset); err != nil {
			_ = file.Close()
			return fmt.Errorf("write mfhd sequence: %w", err)
		}
		return file.Close()
	}
	if err := cmaf.RewritePartSequence(file, sequence); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}

func (n *Native) dateRanges(ts *trackState, seg mpd.Segment, prepared prepared) []timedmeta.DateRange {
	if ts != n.video || len(prepared.events) == 0 {
		return nil
	}
	anchor := timedmeta.ClockAnchor{
		WallClock:        n.segmentTime(ts, seg),
		PresentationTime: prepared.baseTime,
		TimeScale:        ts.init.Track.Timescale,
	}
	if anchor.WallClock.IsZero() || anchor.TimeScale == 0 {
		return nil
	}
	var ranges []timedmeta.DateRange
	for _, message := range prepared.events {
		event, err := timedmeta.FromEmsg(timedmeta.Emsg{
			Version: message.Version, TimeScale: message.Timescale,
			PresentationTimeDelta: message.PresentationTimeDelta,
			PresentationTime:      message.PresentationTime,
			EventDuration:         message.EventDuration, ID: message.ID,
			SchemeIDURI: message.SchemeIDURI, Value: message.Value,
			MessageData: message.MessageData, SegmentPresentationTime: prepared.baseTime,
		})
		if err != nil {
			n.log.Warn("timed metadata ignored", "track", ts.name, "err", err)
			continue
		}
		dateRange, ok, err := event.DateRange(anchor)
		if err != nil {
			n.log.Warn("timed metadata clock mapping failed", "track", ts.name, "err", err)
			continue
		}
		if ok {
			ranges = append(ranges, dateRange)
		}
	}
	return ranges
}

func addUint64(a, b uint64) (uint64, bool) {
	if b > math.MaxUint64-a {
		return 0, false
	}
	return a + b, true
}

func millis(ticks uint64, timescale uint64) (int64, bool) {
	if timescale == 0 {
		return 0, false
	}
	whole := ticks / timescale
	if whole > math.MaxInt64/1000 {
		return 0, false
	}
	hi, lo := bits.Mul64(ticks%timescale, 1000)
	fraction, _ := bits.Div64(hi, lo, timescale)
	value := whole*1000 + fraction
	if value > math.MaxInt64 {
		return 0, false
	}
	return int64(value), true
}

func ticksDuration(ticks uint64, timescale uint64) (time.Duration, bool) {
	if timescale == 0 {
		return 0, false
	}
	whole := ticks / timescale
	if whole > math.MaxInt64/uint64(time.Second) {
		return 0, false
	}
	hi, lo := bits.Mul64(ticks%timescale, uint64(time.Second))
	fraction, _ := bits.Div64(hi, lo, timescale)
	value := whole*uint64(time.Second) + fraction
	if value > math.MaxInt64 {
		return 0, false
	}
	return time.Duration(value), true
}

func continuous(expected, got uint64, timescale uint32) bool {
	if timescale == 0 {
		return expected == got
	}
	tolerance := uint64(timescale) / 100
	if got >= expected {
		return got-expected <= tolerance
	}
	return expected-got <= tolerance
}

func (n *Native) observeBudget(phase string) {
	if n.budgetObserved != nil {
		n.budgetObserved(phase, n.gate.usage())
	}
}

func acquireSlot(ctx context.Context, pool chan struct{}) bool {
	if ctx.Err() != nil {
		return false
	}
	select {
	case pool <- struct{}{}:
		if ctx.Err() != nil {
			<-pool
			return false
		}
		return true
	case <-ctx.Done():
		return false
	}
}

func downloadWorkingSet(maxSegment int64) int64 {
	if maxSegment <= 0 {
		return 1
	}
	next := min(maxSegment, 32<<10)
	var previous int64
	for next < maxSegment {
		previous = next
		if next > maxSegment/2 {
			next = maxSegment
		} else {
			next *= 2
		}
	}
	return addBytes(previous, next)
}

func downloadSlots(budget, maxSegment int64) int {
	peak := downloadWorkingSet(maxSegment)
	slots := int(budget / peak)
	if budget > maxSegment && maxSegment > 0 {
		withDecryptReserve := int((budget - maxSegment) / maxSegment)
		if withDecryptReserve < slots {
			slots = withDecryptReserve
		}
	}
	if slots < 1 {
		return 1
	}
	return slots
}

func decryptSlots(budget, maxSegment int64) int {
	workingSet := segmentWorkingSet(maxSegment)
	if workingSet <= 0 {
		return 1
	}
	slots := int(budget / workingSet)
	if slots < 1 {
		return 1
	}
	return slots
}

func (n *Native) downloadPool() chan struct{} {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.download == nil {
		n.download = make(chan struct{}, downloadSlots(n.gate.capacity(), n.opts.MaxSegmentBytes))
	}
	return n.download
}

func (n *Native) fetchSegment(ctx context.Context, url string) ([]byte, *byteReservation, error) {
	raw, reservation, err := n.fetchSegmentAttempt(ctx, url)
	if err != nil && apperr.IsAuthRejected(err) && n.opts.RefreshSource != nil {
		if refreshed, rErr := n.refreshUpstreamAuth(ctx); rErr == nil && refreshed {
			n.forceResolve.Store(true)
			raw, reservation, err = n.fetchSegmentAttempt(ctx, url)
		}
	}
	return raw, reservation, err
}

func (n *Native) fetchSegmentAttempt(ctx context.Context, url string) ([]byte, *byteReservation, error) {
	if n.fetchCap <= 0 {
		raw, _, reservation, err := fetchBounded(ctx, n.opts.Fetcher, n.gate, n.downloadPool(),
			n.opts.MaxSegmentBytes, url)
		return raw, reservation, err
	}
	for attempt := 0; ; attempt++ {
		capped, cancel := context.WithTimeout(ctx, n.fetchCap<<attempt)
		raw, _, reservation, err := fetchBounded(capped, n.opts.Fetcher, n.gate, n.downloadPool(),
			n.opts.MaxSegmentBytes, url)
		if err == nil {
			cancel()
			return raw, reservation, nil
		}
		slow := capped.Err() != nil && ctx.Err() == nil
		cancel()
		if !slow || attempt == 1 {
			return nil, nil, err
		}
		n.log.Warn("live segment fetch exceeded the media budget, retrying on a fresh connection",
			"cap", n.fetchCap)
	}
}

func fetchBounded(ctx context.Context, fetcher Fetcher, gate *byteGate, pool chan struct{}, maxBytes int64, url string) ([]byte, string, *byteReservation, error) {
	if !acquireSlot(ctx, pool) {
		return nil, "", nil, ctx.Err()
	}
	reservation, err := gate.acquire(ctx, 1)
	if err != nil {
		<-pool
		return nil, "", nil, err
	}
	reservation.onRelease = func() { <-pool }
	var raw []byte
	var finalURL string
	if reserved, ok := fetcher.(reservedFetcher); ok {
		raw, finalURL, err = reserved.FetchReserved(ctx, url, func(liveBytes int64) error {
			if liveBytes > downloadWorkingSet(maxBytes) {
				return errors.New("upstream response too large")
			}
			if !reservation.resizeContext(ctx, liveBytes) {
				return errors.New("segment memory budget exhausted")
			}
			return nil
		})
	} else {
		if !reservation.resizeContext(ctx, maxBytes) {
			reservation.release()
			return nil, "", nil, errors.New("segment memory budget exhausted")
		}
		raw, finalURL, err = fetcher.Fetch(ctx, url)
	}
	if err != nil {
		reservation.release()
		return nil, "", nil, err
	}
	if int64(len(raw)) > maxBytes || int64(cap(raw)) > addBytes(maxBytes, maxBytes) {
		reservation.release()
		return nil, "", nil, errors.New("upstream response too large")
	}
	if int64(cap(raw)) > maxBytes {
		peak := addBytes(int64(cap(raw)), int64(len(raw)))
		if !reservation.resizeContext(ctx, peak) {
			reservation.release()
			return nil, "", nil, errors.New("segment memory budget exhausted")
		}
		exact := make([]byte, len(raw))
		copy(exact, raw)
		raw = exact
	}
	if !reservation.resizeContext(ctx, int64(cap(raw))) {
		reservation.release()
		return nil, "", nil, errors.New("segment memory budget exhausted")
	}
	return raw, finalURL, reservation, nil
}

func (n *Native) acquireDecrypt(ctx context.Context) chan struct{} {
	n.mu.Lock()
	if n.decrypt == nil {
		n.decrypt = make(chan struct{}, defaultPrefetch)
	}
	pool := n.decrypt
	n.mu.Unlock()
	if ctx.Err() != nil {
		return nil
	}
	select {
	case pool <- struct{}{}:
		if ctx.Err() != nil {
			<-pool
			return nil
		}
		return pool
	case <-ctx.Done():
		return nil
	}
}

func (n *Native) prepare(ctx context.Context, ts *trackState, seg mpd.Segment) (res prepared) {
	n.segmentsFetched.Add(1)
	raw, reservation, err := n.fetchSegment(ctx, seg.URL)
	if err != nil {
		n.segmentFetchErrs.Add(1)
		res.err = fmt.Errorf("fetch segment %s#%d: %w", ts.rep.ID, seg.Number, err)
		return res
	}
	defer reservation.release()
	n.observeBudget("ciphertext")
	if n.opts.MaxSegmentBytes > 0 && int64(len(raw)) > n.opts.MaxSegmentBytes {
		n.segmentFetchErrs.Add(1)
		res.err = fmt.Errorf("segment %s#%d is %d bytes, over the limit", ts.rep.ID, seg.Number, len(raw))
		return res
	}
	reservation.shrink(int64(cap(raw)))
	ts.observe(len(raw))
	if ts.init.Track.Kind == cmaf.KindText {
		return n.prepareText(ctx, ts, seg, raw, reservation)
	}

	pool := n.acquireDecrypt(ctx)
	if pool == nil {
		res.err = ctx.Err()
		return res
	}
	if !n.opts.LLHLS {
		if !reservation.resizeContext(ctx, segmentWorkingSet(int64(cap(raw)))) {
			<-pool
			res.err = errors.New("segment memory budget exhausted")
			return res
		}
		var clear *cmaf.Segment
		var decryptErr error
		activeKeys := n.currentKeys()
		if ts.init.Track.Encrypted && ts.init.Track.KID != "" {
			if _, ok := activeKeys[ts.init.Track.KID]; !ok && n.opts.ResolveKeys != nil {
				_ = n.ensureKIDs(ctx, []string{ts.init.Track.KID}, ts.rep.Protections)
				activeKeys = n.currentKeys()
			}
		}
		res.staged, err = n.pub.StageWrite(func(dst io.Writer) error {
			clear, decryptErr = ts.init.DecryptOwnedTo(raw, activeKeys, dst)
			if decryptErr != nil {
				return decryptErr
			}
			if n.stagePrepare != nil {
				return n.stagePrepare()
			}
			return nil
		})
		<-pool
		if clear != nil {
			n.decryptNanos.Add(int64(clear.DecryptDuration))
		}
		if decryptErr != nil {
			if unsupported, ok := cmaf.Unsupported(decryptErr); ok && unsupported.Reason == cmaf.ReasonMissingKey {
				n.keyMismatches.Add(1)
			}
			res.err = fmt.Errorf("decrypt segment %s#%d: %w", ts.rep.ID, seg.Number, decryptErr)
			return res
		}
		if err != nil {
			res.err = err
			return res
		}
		n.observeBudget("plaintext")
		res.baseTime = clear.BaseTime
		res.duration = clear.Duration
		res.events = clear.Events
		res.dur = seg.Seconds(ts.rep.Addressing.Timescale)
		if clear.Duration > 0 && ts.init.Track.Timescale > 0 {
			res.dur = float64(clear.Duration) / float64(ts.init.Track.Timescale)
		}
		reservation.release()
		n.observeBudget("staged")
		return res
	}
	activeKeys := n.currentKeys()
	if ts.init.Track.Encrypted && ts.init.Track.KID != "" {
		if _, ok := activeKeys[ts.init.Track.KID]; !ok && n.opts.ResolveKeys != nil {
			_ = n.ensureKIDs(ctx, []string{ts.init.Track.KID}, ts.rep.Protections)
			activeKeys = n.currentKeys()
		}
	}
	clear, err := ts.init.DecryptOwnedReserved(raw, activeKeys, func(clearCapacity int64) error {
		if !reservation.resizeContext(ctx, addBytes(int64(cap(raw)), clearCapacity)) {
			return errors.New("segment memory budget exhausted")
		}
		return nil
	})
	<-pool
	if clear != nil {
		n.decryptNanos.Add(int64(clear.DecryptDuration))
	}
	if err != nil {
		if u, ok := cmaf.Unsupported(err); ok && u.Reason == cmaf.ReasonMissingKey {
			n.keyMismatches.Add(1)
		}
		res.err = fmt.Errorf("decrypt segment %s#%d: %w", ts.rep.ID, seg.Number, err)
		return res
	}
	n.observeBudget("plaintext")
	if len(raw) > 0 && len(clear.Clear) > 0 && &raw[0] == &clear.Clear[0] {
		reservation.shrink(int64(cap(raw)))
	}

	res.baseTime = clear.BaseTime
	res.duration = clear.Duration
	res.events = clear.Events
	res.dur = seg.Seconds(ts.rep.Addressing.Timescale)
	if clear.Duration > 0 && ts.init.Track.Timescale > 0 {
		res.dur = float64(clear.Duration) / float64(ts.init.Track.Timescale)
	}
	if n.opts.LLHLS {
		res.parts = n.prepareParts(ctx, ts, raw, clear.Clear, reservation)
	}
	if n.stagePrepare != nil {
		if err := n.stagePrepare(); err != nil {
			res.err = err
			return res
		}
	}
	res.staged, err = n.pub.Stage(clear.Clear)
	reservation.release()
	n.observeBudget("staged")
	if err != nil {
		res.err = err
	}
	return res
}

func (n *Native) prepareParts(ctx context.Context, ts *trackState, raw, clear []byte, reservation *byteReservation) []preparedPart {
	if ts.init.Track.Kind == cmaf.KindText || n.opts.PartTarget <= 0 {
		return nil
	}
	baseLive := addBytes(int64(cap(raw)), int64(cap(clear)))
	if len(raw) > 0 && len(clear) > 0 && &raw[0] == &clear[0] {
		baseLive = int64(cap(raw))
	}
	partOverhead := min(max(int64(len(clear))/2, 256<<10), 2<<20)
	peak := addBytes(baseLive, partOverhead)
	if peak > n.gate.capacity() || !reservation.resizeContext(ctx, peak) {
		n.log.Warn("LL-HLS parts skipped for memory budget", "track", ts.name, "segment_bytes", len(clear))
		return nil
	}
	defer reservation.shrink(baseLive)
	var prepared []preparedPart
	var stageFailed error
	err := ts.init.SplitPartsEach(clear, n.opts.PartTarget, func(part cmaf.Part) error {
		duration := float64(part.Duration) / float64(ts.init.Track.Timescale)
		if duration <= 0 {
			return nil
		}
		staged, stageErr := n.pub.Stage(part.Data)
		if stageErr != nil {
			stageFailed = stageErr
			return stageErr
		}
		prepared = append(prepared, preparedPart{
			staged:         staged,
			duration:       duration,
			independent:    part.Independent,
			sequenceOffset: part.SequenceOffset,
		})
		return nil
	})
	if err != nil {
		for _, part := range prepared {
			n.pub.Discard(part.staged)
		}
		if stageFailed != nil {
			n.log.Warn("LL-HLS part staging failed; publishing whole segment", "track", ts.name, "err", stageFailed)
		} else {
			n.log.Warn("LL-HLS part split failed; publishing whole segment", "track", ts.name, "err", err)
		}
		return nil
	}
	return prepared
}

func (n *Native) prepareText(ctx context.Context, ts *trackState, seg mpd.Segment, raw []byte, reservation *byteReservation) (res prepared) {
	if !reservation.resizeContext(ctx, addBytes(int64(cap(raw)), int64(len(raw)))) {
		res.err = errors.New("text segment memory budget exhausted")
		return res
	}
	pool := n.acquireDecrypt(ctx)
	if pool == nil {
		res.err = ctx.Err()
		return res
	}
	started := time.Now()
	decoded, err := ts.init.DecodeTextOwned(raw, n.currentKeys())
	<-pool
	n.decryptNanos.Add(int64(time.Since(started)))
	if err != nil {
		res.err = fmt.Errorf("decode text segment %s#%d: %w", ts.rep.ID, seg.Number, err)
		return res
	}
	if decoded.Timescale == 0 {
		res.err = fmt.Errorf("decode text segment %s#%d: zero timescale", ts.rep.ID, seg.Number)
		return res
	}
	windowStart, ok := ticksDuration(decoded.BaseTime, uint64(decoded.Timescale))
	if !ok {
		res.err = fmt.Errorf("decode text segment %s#%d: start time overflows", ts.rep.ID, seg.Number)
		return res
	}
	windowDuration, ok := ticksDuration(decoded.Duration, uint64(decoded.Timescale))
	if !ok || windowDuration <= 0 {
		windowDuration, ok = ticksDuration(seg.Duration, ts.rep.Addressing.Timescale)
	}
	if !ok || windowDuration <= 0 || windowStart > time.Duration(math.MaxInt64)-windowDuration {
		res.err = fmt.Errorf("decode text segment %s#%d: invalid duration", ts.rep.ID, seg.Number)
		return res
	}
	var cues []subtitle.Cue
	for _, sample := range decoded.Samples {
		if sample.PresentationTime < 0 {
			continue
		}
		decodeTime, decodeOK := ticksDuration(sample.DecodeTime, uint64(decoded.Timescale))
		start, startOK := ticksDuration(uint64(sample.PresentationTime), uint64(decoded.Timescale))
		duration, durationOK := ticksDuration(uint64(sample.Duration), uint64(decoded.Timescale))
		if !decodeOK || !startOK || !durationOK || duration <= 0 || start > time.Duration(math.MaxInt64)-duration {
			continue
		}
		parsed, parseErr := subtitle.ParseSTPPSample(subtitle.STPPSample{
			DecodeTime: decodeTime, Start: start, End: start + duration,
			Duration: duration, Payload: sample.Payload,
		}, subtitle.TimingParameters{})
		if parseErr != nil {
			n.log.Warn("TTML sample ignored", "track", ts.name, "segment", seg.Number, "err", parseErr)
			continue
		}
		cues = append(cues, parsed...)
	}
	webvtt, err := subtitle.NewWebVTTSegment(cues, windowStart, windowStart+windowDuration,
		mpegTimestamp(decoded.BaseTime, uint64(decoded.Timescale)))
	if err != nil {
		res.err = err
		return res
	}
	payload, err := subtitle.MarshalWebVTT(webvtt)
	if err != nil {
		res.err = err
		return res
	}
	if !reservation.resizeContext(ctx, addBytes(int64(cap(raw)), int64(cap(payload)))) {
		res.err = errors.New("WebVTT segment memory budget exhausted")
		return res
	}
	res.staged, err = n.pub.Stage(payload)
	if err != nil {
		res.err = err
		return res
	}
	res.baseTime = decoded.BaseTime
	res.duration = decoded.Duration
	res.events = decoded.Events
	res.dur = windowDuration.Seconds()
	reservation.release()
	n.observeBudget("staged_text")
	return res
}

func mpegTimestamp(ticks, timescale uint64) uint64 {
	if timescale == 0 {
		return 0
	}
	whole := ticks / timescale
	if whole > math.MaxUint64/90000 {
		return 0
	}
	return (whole*90000 + (ticks%timescale)*90000/timescale) & ((1 << 33) - 1)
}

func (n *Native) run(ctx context.Context, pres *mpd.Presentation) {
	defer close(n.done)

	if !pres.Dynamic {
		if err := n.advance(ctx, pres); err != nil {
			n.fail(err)
			return
		}
		n.pub.Complete()
		<-ctx.Done()
		return
	}

	interval := pres.MinimumUpdatePeriod
	if interval <= 0 {
		interval = defaultRefreshInterval
	}
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}

		n.manifestRefreshes.Add(1)
		next, err := n.refreshManifest(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			n.manifestErrs.Add(1)
			safeMsg := safeLogError(err)
			n.lastManifestErr.Store(&safeMsg)
			n.log.Warn("mpd refresh failed", "err", safeMsg)
			timer.Reset(interval)
			continue
		}
		n.lastManifestErr.Store(nil)
		n.lastManifestOK = n.now()
		advanceErr := n.advance(ctx, next)
		if advanceErr != nil {
			if ctx.Err() != nil {
				return
			}
			var fatal *fatalError
			if errors.As(advanceErr, &fatal) {
				n.fail(advanceErr)
				return
			}
			n.log.Warn("segment publish failed", "err", advanceErr)
		} else if !next.Dynamic {
			n.pub.Complete()
			<-ctx.Done()
			return
		}
		if next.Dynamic {
			if err := n.checkStalled(); err != nil {
				n.fail(err)
				return
			}
		}
		if p := next.MinimumUpdatePeriod; p > 0 {
			interval = p
		}
		timer.Reset(interval)
	}
}

func (n *Native) refreshManifest(ctx context.Context) (*mpd.Presentation, error) {
	entry := n.currentEntryURL()
	if n.forceResolve.Swap(false) && n.refresh != entry {
		n.log.Warn("media stalled on the pinned session, re-resolving from the entry url",
			"pinned", safeLogURL(n.refresh))
		return n.resolveEntry(ctx)
	}

	pres, err := fetchManifest(ctx, n.opts, n.refresh)
	if err == nil {
		n.refresh = pres.Refresh
		return pres, nil
	}
	if ctx.Err() != nil {
		return nil, err
	}
	if n.refresh != entry {
		n.log.Warn("pinned manifest failed, re-resolving from the entry url",
			"pinned", safeLogURL(n.refresh), "err", safeLogError(err))
		pres, err = n.resolveEntry(ctx)
		if err == nil {
			return pres, nil
		}
	}
	if apperr.IsAuthRejected(err) && n.opts.RefreshSource != nil {
		if refreshed, rErr := n.refreshUpstreamAuth(ctx); rErr == nil && refreshed {
			return n.resolveEntry(ctx)
		}
	}
	return nil, err
}

func safeLogURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "<redacted-url>"
	}
	return (&url.URL{Scheme: parsed.Scheme, Host: parsed.Host}).String()
}

func safeLogError(err error) string {
	if err == nil {
		return ""
	}
	return logURLPattern.ReplaceAllStringFunc(err.Error(), safeLogURL)
}

func (n *Native) checkStalled() error {
	if n.opts.StallTimeout <= 0 {
		return nil
	}
	now := n.now()
	if now.Sub(n.lastManifestOK) > n.opts.StallTimeout {
		return nil
	}
	if n.video != nil && now.Sub(n.video.lastProgress) > n.opts.StallTimeout {
		return &fatalError{WrapStageError(StageTimelineStall,
			fmt.Errorf("no segment published for %s while the manifest kept updating", n.opts.StallTimeout))}
	}
	for _, ts := range n.tracks() {
		if ts.idle || ts.init.Track.Kind == cmaf.KindText {
			continue
		}
		if now.Sub(ts.lastProgress) <= n.opts.StallTimeout {
			return nil
		}
	}
	return &fatalError{WrapStageError(StageTimelineStall,
		fmt.Errorf("no segment published for %s while the manifest kept updating", n.opts.StallTimeout))}
}

func (n *Native) resolveEntry(ctx context.Context) (*mpd.Presentation, error) {
	pres, err := fetchManifest(ctx, n.opts, n.currentEntryURL())
	if err != nil {
		if apperr.IsAuthRejected(err) && n.opts.RefreshSource != nil {
			if refreshed, rErr := n.refreshUpstreamAuth(ctx); rErr == nil && refreshed {
				pres, err = fetchManifest(ctx, n.opts, n.currentEntryURL())
			}
		}
		if err != nil {
			return nil, err
		}
	}
	n.reresolves.Add(1)
	n.refresh = pres.Refresh
	return pres, nil
}

type fatalError struct{ err error }

func (e *fatalError) Error() string { return e.err.Error() }
func (e *fatalError) Unwrap() error { return e.err }

func (n *Native) refreshPlan(ctx context.Context, pres *mpd.Presentation) error {
	var replan *Plan
	for _, ts := range n.tracks() {
		if rep, ok := findRepresentation(pres, ts.rep); ok {
			ts.rep = rep
			continue
		}
		if replan == nil {
			plan, err := PlanFromManifestWithSelection(pres, n.opts.PreferHeight, n.opts.Selection)
			if err != nil || !plan.Native() {
				return &fatalError{fmt.Errorf("representation %s is gone and the manifest is no longer usable: %s",
					ts.rep.ID, plan.Reason)}
			}
			replan = &plan
		}
		rep, ok := replacementFor(*replan, ts)
		if !ok {
			if ts.init.Track.Kind == cmaf.KindText {
				n.log.Warn("subtitle representation disappeared from the manifest", "track", ts.name, "representation", ts.rep.ID)
				continue
			}
			return &fatalError{fmt.Errorf("representation %s disappeared from the manifest", ts.rep.ID)}
		}
		n.log.Warn("representation was replaced in the manifest",
			"track", ts.name, "was", ts.rep.ID, "now", rep.ID)
		ts.rep = rep
		if err := n.reanchor(ctx, ts, reasonReplaced); err != nil {
			return err
		}
	}
	return nil
}

func replacementFor(plan Plan, ts *trackState) (mpd.Representation, bool) {
	switch ts.init.Track.Kind {
	case cmaf.KindVideo:
		if ts.name == trackVideo {
			return plan.Video, plan.Video.ID != ""
		}
		for _, video := range plan.Videos {
			if video.Width == ts.rep.Width && video.Height == ts.rep.Height {
				return video, true
			}
		}
	case cmaf.KindAudio:
		for _, audio := range plan.Audios {
			if ts.rep.Lang != "" && audio.Lang == ts.rep.Lang {
				return audio, true
			}
		}
		for _, audio := range plan.Audios {
			if ts.rep.Group != "" && audio.Group == ts.rep.Group {
				return audio, true
			}
		}
		if len(plan.Audios) == 1 {
			return plan.Audios[0], true
		}
	case cmaf.KindText:
		for _, text := range plan.Texts {
			if ts.rep.Lang != "" && text.Lang == ts.rep.Lang {
				return text, true
			}
		}
		if len(plan.Texts) == 1 {
			return plan.Texts[0], true
		}
	}
	return mpd.Representation{}, false
}

func findRepresentation(pres *mpd.Presentation, current mpd.Representation) (mpd.Representation, bool) {
	if len(pres.Periods) == 0 {
		return mpd.Representation{}, false
	}
	for _, rep := range pres.Periods[0].Representations {
		if current.TrackKey != "" && rep.TrackKey == current.TrackKey {
			return rep, true
		}
		if current.TrackKey == "" && rep.ID == current.ID && rep.Group == current.Group {
			return rep, true
		}
	}
	return mpd.Representation{}, false
}

func (n *Native) advance(ctx context.Context, pres *mpd.Presentation) error {
	if err := n.refreshPlan(ctx, pres); err != nil {
		return err
	}
	tracks := n.tracks()
	errs := make([]error, len(tracks))
	var wg sync.WaitGroup
	for i, ts := range tracks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = n.advanceTrack(ctx, pres, ts)
		}()
	}
	wg.Wait()
	for i, ts := range tracks {
		if ts.init.Track.Kind == cmaf.KindText && errs[i] != nil {
			n.log.Warn("subtitle rendition advance failed", "track", ts.name, "err", errs[i])
			errs[i] = nil
		}
	}
	return errors.Join(errs...)
}

func (n *Native) advanceTrack(ctx context.Context, pres *mpd.Presentation, ts *trackState) error {
	if pres.Dynamic && !n.trackWanted(ts) {
		if !ts.idle {
			ts.idle = true
			n.log.Info("rendition idle, pausing its upstream pull", "track", ts.name)
		}
		return nil
	}
	sourceNow := n.sourceNow()
	if pres.Dynamic && ts.hasLast && !ts.idle {
		pending, newestTime, hasAny, err := pres.AvailableSegmentsAfter(0, ts.rep, sourceNow, ts.lastTime)
		if err != nil {
			return err
		}
		if !hasAny {
			return nil
		}
		if reason, ok := n.needsReanchorTime(ts, newestTime); ok {
			if reason == reasonNoProgress {
				n.forceResolve.Store(true)
				if ts.hasReanchoredFrozen && newestTime == ts.reanchoredFrozenTime {
					ts.lastReanchorAt = n.now()
					return nil
				}
			}
			segs, fullErr := pres.AvailableSegments(0, ts.rep, sourceNow)
			if fullErr != nil || len(segs) == 0 {
				return fullErr
			}
			if err := n.reanchor(ctx, ts, reason); err != nil {
				return err
			}
			if reason == reasonNoProgress && ts.hasMaxSeen && newestTime <= ts.maxSeenTime {
				ts.noProgressReanchor = true
				ts.hasReanchoredFrozen = true
				ts.reanchoredFrozenTime = newestTime
			} else {
				ts.noProgressReanchor = false
				ts.hasMaxSeen = false
				ts.hasReanchoredFrozen = false
			}
			err := n.publishSegments(ctx, ts, n.startWindow(pres, segs))
			ts.noProgressReanchor = false
			return err
		}
		if ts != n.video {
			pending = n.holdBehindVideo(ts, pending)
		}
		return n.publishSegments(ctx, ts, pending)
	}

	segs, err := pres.AvailableSegments(0, ts.rep, sourceNow)
	if err != nil {
		return err
	}
	if len(segs) == 0 {
		return nil
	}
	if pres.Dynamic && ts.idle {
		ts.idle = false
		ts.hasLast = false
		ts.forceDiscontinuity = true
		n.log.Info("rendition rewarming to the live edge", "track", ts.name)
		pending := n.startWindow(pres, segs)
		if ts != n.video {
			pending = n.holdBehindVideo(ts, pending)
		}
		return n.publishSegments(ctx, ts, pending)
	}
	if pres.Dynamic && ts.init.Track.Kind == cmaf.KindText && !ts.hasLast && !ts.forceDiscontinuity {
		pending := n.startWindow(pres, segs)
		if ts != n.video {
			pending = n.holdBehindVideo(ts, pending)
		}
		return n.publishSegments(ctx, ts, pending)
	}

	pending := make([]mpd.Segment, 0, len(segs))
	for _, seg := range segs {
		if !ts.hasLast || seg.Time > ts.lastTime {
			pending = append(pending, seg)
		}
	}
	if ts != n.video {
		pending = n.holdBehindVideo(ts, pending)
	}
	return n.publishSegments(ctx, ts, pending)
}

func (n *Native) holdBehindVideo(ts *trackState, pending []mpd.Segment) []mpd.Segment {
	watermark := n.video.readyMillis.Load()
	if watermark < 0 || len(pending) == 0 {
		return pending
	}
	hold := n.opts.PrimaryTrackHold.Milliseconds()
	limit := int64(math.MaxInt64)
	if hold <= math.MaxInt64-watermark {
		limit = watermark + hold
	}
	timescale := ts.rep.Addressing.Timescale
	for i, seg := range pending {
		if start, ok := millis(seg.Time, timescale); ok && start > limit {
			n.trackHolds.Add(1)
			n.log.Info("holding rendition behind the primary video watermark", "track", ts.name,
				"video_ready_ms", watermark, "rendition_start_ms", start, "held", len(pending)-i)
			if i == 0 {
				ts.lastHeld = n.now()
			}
			return pending[:i]
		}
	}
	return pending
}

const (
	reasonRollback   = "timeline_rollback"
	reasonNoProgress = "no_progress"
	reasonReplaced   = "representation_replaced"
)

func (n *Native) needsReanchor(ts *trackState, segs []mpd.Segment) (string, bool) {
	if !ts.hasLast || len(segs) == 0 {
		return "", false
	}
	return n.needsReanchorTime(ts, segs[len(segs)-1].Time)
}

func (n *Native) needsReanchorTime(ts *trackState, newestTime uint64) (string, bool) {
	if !ts.hasLast {
		return "", false
	}
	if newestTime < ts.lastTime {
		return reasonRollback, true
	}

	reference := ts.lastProgress
	if ts.lastHeld.After(reference) {
		reference = ts.lastHeld
	}
	if ts.lastReanchorAt.After(reference) {
		reference = ts.lastReanchorAt
	}
	if n.opts.ReanchorAfter > 0 && n.now().Sub(reference) > n.opts.ReanchorAfter {
		return reasonNoProgress, true
	}
	return "", false
}

func (n *Native) reanchor(ctx context.Context, ts *trackState, reason string) error {
	count := n.reanchors.Add(1)
	ts.lastReanchorAt = n.now()
	n.log.Warn("live re-anchor", "track", ts.name, "reason", reason, "count", count)

	limit := min(n.opts.MaxSegmentBytes, int64(defaultMaxInitBytes))
	init, reservation, err := loadInit(ctx, n.opts, ts.rep, limit)
	if err != nil {
		return err
	}
	defer reservation.release()

	if init.Track.Codec != ts.init.Track.Codec {
		return &fatalError{WrapStageError(StageTrackChange,
			fmt.Errorf("codec changed from %s to %s on %s; cannot continue natively",
				ts.init.Track.Codec, init.Track.Codec, ts.rep.ID))}
	}
	if init.Track.Encrypted && init.Track.KID != "" && init.Track.KID != ts.init.Track.KID {
		if _, ok := n.currentKeys()[init.Track.KID]; !ok {
			if err := n.ensureKIDs(ctx, []string{init.Track.KID}, ts.rep.Protections); err != nil {
				return &fatalError{err}
			}
			if _, ok := n.currentKeys()[init.Track.KID]; !ok {
				return &fatalError{WrapStageError(StageKeyResolve,
					fmt.Errorf("no key for the new kid %s on %s", init.Track.KID, ts.rep.ID))}
			}
		}
	}

	initHash := sha256.Sum256(init.Clear)
	if initHash != ts.initHash {
		if err := n.pub.PublishInit(ts.name, init.Clear); err != nil {
			return err
		}
		n.log.Info("init segment changed", "track", ts.name)
	}
	init.Clear = nil
	ts.init = init
	ts.initHash = initHash
	ts.hasLast = false
	ts.hasExpected = false
	ts.forceDiscontinuity = true
	return nil
}

func (n *Native) fail(err error) {
	n.mu.Lock()
	if n.err == nil {
		n.err = err
	}
	n.mu.Unlock()
}

func packMode(pres *mpd.Presentation, plan Plan) string {
	kind := "static"
	if pres.Dynamic {
		kind = "dynamic"
	}
	switch plan.Video.Addressing.Mode {
	case mpd.AddressingTemplateTimeline:
		return kind + "_timeline"
	case mpd.AddressingTemplateDuration:
		return kind + "_duration"
	case mpd.AddressingList:
		return kind + "_list"
	default:
		return kind
	}
}

func (n *Native) Publication() *hls.Publisher { return n.pub }
func (n *Native) Engine() string              { return n.plan.Engine }

const wantTrackDebounceNanos = int64(50 * time.Millisecond)

func (n *Native) WantTrack(name string) {
	if name == hls.MasterName {
		stamp := n.now().UnixNano()
		for _, ts := range n.tracks() {
			markTrackWanted(ts, stamp)
		}
		return
	}
	trackName := extractWantedTrackName(name)
	if n.trackByName != nil {
		if ts, ok := n.trackByName[trackName]; ok {
			markTrackWanted(ts, n.now().UnixNano())
		}
		return
	}
	for _, ts := range n.tracks() {
		if ts.name == trackName || (len(name) > len(ts.name) && name[len(ts.name)] == '-' && strings.HasPrefix(name, ts.name)) {
			markTrackWanted(ts, n.now().UnixNano())
			return
		}
	}
}

func markTrackWanted(ts *trackState, stamp int64) {
	prev := ts.lastWanted.Load()
	if stamp >= prev && stamp-prev < wantTrackDebounceNanos {
		return
	}
	ts.lastWanted.Store(stamp)
}

func extractWantedTrackName(name string) string {
	if stem, ok := strings.CutSuffix(name, ".m3u8"); ok {
		return stem
	}
	if idx := strings.LastIndex(name, "-part-"); idx > 0 {
		return name[:idx]
	}
	if stem, ok := strings.CutSuffix(name, "-init.mp4"); ok {
		return stem
	}
	if stem, ok := strings.CutSuffix(name, ".mp4"); ok {
		if dash := strings.LastIndexByte(stem, '-'); dash > 0 && hasAllDigits(stem[dash+1:]) {
			if initStem, initOK := strings.CutSuffix(stem[:dash], "-init"); initOK {
				return initStem
			}
		}
	}
	for _, ext := range [2]string{".m4s", ".vtt"} {
		if stem, ok := strings.CutSuffix(name, ext); ok {
			if dash := strings.LastIndexByte(stem, '-'); dash > 0 && hasAllDigits(stem[dash+1:]) {
				return stem[:dash]
			}
		}
	}
	return name
}

func hasAllDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return len(s) > 0
}

func (n *Native) trackWanted(ts *trackState) bool {
	if ts == n.video || n.opts.RenditionIdle < 0 {
		return true
	}
	return n.now().Sub(time.Unix(0, ts.lastWanted.Load())) < n.opts.RenditionIdle
}
func (n *Native) PackMode() string      { return n.packMode }
func (n *Native) Done() <-chan struct{} { return n.done }

func (n *Native) Reanchors() uint64 { return n.reanchors.Load() }

func (n *Native) Err() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.err
}

func (n *Native) IntentionalStop() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.intentional
}

func (n *Native) Stop() error {
	n.mu.Lock()
	n.intentional = true
	n.mu.Unlock()
	n.cancel()
	<-n.done
	return nil
}
