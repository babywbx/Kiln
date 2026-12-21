package packager

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/babywbx/kiln/modules/apperr"
	"github.com/babywbx/kiln/modules/config"
	"github.com/babywbx/kiln/modules/packager/cmaf"
	"github.com/babywbx/kiln/modules/packager/hls"
	"github.com/babywbx/kiln/modules/packager/mpd"
)

type NativeAdapter struct {
	StartSegments    int
	Prefetch         int
	MaxSegmentBytes  int64
	PrimaryTrackHold time.Duration
	StallTimeout     time.Duration
	LLHLS            bool
	PartTarget       time.Duration
	ReanchorAfter    time.Duration
	RenditionIdle    time.Duration
	SegmentFetchCap  time.Duration
	ManifestRetries  int

	newFetcher   func(req Request) Fetcher
	playlistSize int
	grace        time.Duration
	now          func() time.Time

	gate     *byteGate
	init     chan struct{}
	download chan struct{}
	decrypt  chan struct{}
}

func NewNativeAdapter(newFetcher func(req Request) Fetcher, playlistSize int, grace time.Duration) *NativeAdapter {
	return &NativeAdapter{
		newFetcher:   newFetcher,
		playlistSize: playlistSize,
		grace:        grace,
		gate:         newByteGate(defaultInflightBytes),
		init:         make(chan struct{}, 1),
		download:     make(chan struct{}, downloadSlots(defaultInflightBytes, defaultMaxSegmentBytes)),
		decrypt:      make(chan struct{}, decryptSlots(defaultInflightBytes, defaultMaxSegmentBytes)),
	}
}

func (a *NativeAdapter) SetInflightBytes(limit int64) {
	a.gate = newByteGate(limit)
	maxSegmentBytes := a.MaxSegmentBytes
	if maxSegmentBytes <= 0 {
		maxSegmentBytes = defaultMaxSegmentBytes
	}
	a.download = make(chan struct{}, downloadSlots(a.gate.capacity(), maxSegmentBytes))
	a.decrypt = make(chan struct{}, decryptSlots(a.gate.capacity(), maxSegmentBytes))
}

func (a *NativeAdapter) Start(ctx context.Context, req Request) (Job, error) {
	keys, err := keySet(req.Keys, req.AllowClear || req.ResolveKeys != nil)
	if err != nil {
		return nil, &FallbackError{Reason: ReasonMissingKey, Allowed: false, Err: err}
	}
	native, err := StartNative(ctx, Options{
		ManifestURL:             req.SourceURL,
		Dir:                     req.WorkDir,
		Keys:                    keys,
		Fetcher:                 a.newFetcher(req),
		PreferHeight:            req.PreferHeight,
		PreferredAudioLanguages: append([]string(nil), req.PreferredAudioLanguages...),
		Selection:               req.Selection,
		PlaylistSize:            a.playlistSize,
		LLHLS:                   a.LLHLS,
		PartTarget:              a.PartTarget,
		StartSegments:           a.StartSegments,
		Prefetch:                a.Prefetch,
		MaxSegmentBytes:         a.MaxSegmentBytes,
		PrimaryTrackHold:        a.PrimaryTrackHold,
		StallTimeout:            a.StallTimeout,
		ReanchorAfter:           a.ReanchorAfter,
		RenditionIdle:           a.RenditionIdle,
		SegmentFetchCap:         a.SegmentFetchCap,
		ManifestRetries:         a.ManifestRetries,
		Gate:                    a.gate,
		InitPool:                a.init,
		DownloadPool:            a.download,
		DecryptPool:             a.decrypt,
		Grace:                   a.grace,
		SourceResolveMS:         req.SourceResolveMS,
		RefreshSource:           req.RefreshSource,
		ResolveKeys:             req.ResolveKeys,
		Now:                     a.now,
		Log:                     req.Log,
	})
	if err != nil {
		return nil, err
	}
	return &nativeJob{native: native, pub: &nativePublication{pub: native.Publication(), native: native, dir: req.WorkDir}}, nil
}

func keySet(pairs []config.KeyPair, allowEmpty bool) (cmaf.KeySet, error) {
	if len(pairs) == 0 {
		if allowEmpty {
			return cmaf.KeySet{}, nil
		}
		return nil, errors.New("no decryption keys configured")
	}
	m := make(map[string]string, len(pairs))
	for _, p := range pairs {
		m[p.KID] = p.Key
	}
	return cmaf.NewKeySet(m)
}

type nativeJob struct {
	native *Native
	pub    *nativePublication
}

func (j *nativeJob) Publication() Publication { return j.pub }
func (j *nativeJob) Engine() string           { return j.native.Engine() }
func (j *nativeJob) PackMode() string         { return j.native.PackMode() }
func (j *nativeJob) FallbackReason() string   { return "" }
func (j *nativeJob) Done() <-chan struct{}    { return j.native.Done() }
func (j *nativeJob) Err() error               { return j.native.Err() }
func (j *nativeJob) Stop() error              { return j.native.Stop() }
func (j *nativeJob) IntentionalStop() bool    { return j.native.IntentionalStop() }
func (j *nativeJob) Stats() Stats             { return j.native.Stats() }

type nativePublication struct {
	pub    *hls.Publisher
	native *Native
	dir    string
}

func (p *nativePublication) Master() string { return hls.MasterName }

func (p *nativePublication) Playlist(name string) ([]byte, bool) {
	if !strings.HasSuffix(name, ".m3u8") {
		return nil, false
	}
	p.native.WantTrack(name)
	return p.pub.Playlist(name)
}

func (p *nativePublication) PlaylistContext(ctx context.Context, name string, request PlaylistRequest) (PlaylistView, bool, error) {
	p.native.WantTrack(name)
	view, ok, err := p.pub.PlaylistContext(ctx, name, hls.PlaylistRequest{
		PlaylistOptions: hls.PlaylistOptions{Skip: request.Skip},
		MSN:             request.MSN, Part: request.Part,
	})
	return PlaylistView{Body: view.Body, Revision: view.Revision}, ok, err
}

func (p *nativePublication) Asset(name string) (Asset, bool) {
	p.native.WantTrack(name)
	path, modTime, ok := p.pub.AssetInfo(name)
	if !ok {
		return Asset{}, false
	}
	return Asset{Path: path, Immutable: true, ModTime: modTime}, true
}

func (p *nativePublication) AssetContext(ctx context.Context, name string) (Asset, bool, error) {
	p.native.WantTrack(name)
	path, modTime, ok, err := p.pub.AssetInfoContext(ctx, name)
	if err != nil || !ok {
		return Asset{}, ok, err
	}
	return Asset{Path: path, Immutable: true, ModTime: modTime}, true, nil
}

type AdaptivePackager struct {
	native *NativeAdapter
	ffmpeg Packager
	log    *slog.Logger
}

func NewAdaptivePackager(native *NativeAdapter, ffmpeg Packager, log *slog.Logger) *AdaptivePackager {
	if log == nil {
		log = slog.Default()
	}
	return &AdaptivePackager{native: native, ffmpeg: ffmpeg, log: log}
}

func (a *AdaptivePackager) Start(ctx context.Context, req Request) (Job, error) {
	strategy := req.Engine
	if strategy == "" {
		strategy = StrategyAuto
	}
	if !ValidStrategy(strategy) {
		return nil, apperr.New(apperr.CodeInvalid, 400, fmt.Sprintf("unknown engine %q", strategy))
	}

	if strategy == StrategyFFmpeg {
		return a.startFFmpeg(ctx, req, "")
	}

	var dynMu sync.Mutex
	var dynamicKeys []config.KeyPair
	recording := true
	origResolveKeys := req.ResolveKeys
	if origResolveKeys != nil {
		req.ResolveKeys = func(kCtx context.Context, src string, kids []string, prots []mpd.ProtectionInfo) ([]config.KeyPair, error) {
			pairs, kErr := origResolveKeys(kCtx, src, kids, prots)
			if kErr == nil && len(pairs) > 0 {
				dynMu.Lock()
				if recording {
					dynamicKeys = append(dynamicKeys, pairs...)
				}
				dynMu.Unlock()
			}
			return pairs, kErr
		}
	}

	job, err := a.native.Start(ctx, cleanWorkDir(req, "native"))
	dynMu.Lock()
	recording = false
	collectedKeys := dynamicKeys
	dynamicKeys = nil
	dynMu.Unlock()
	if err == nil {
		return job, nil
	}

	if ctx.Err() != nil {
		return nil, err
	}

	reason := ReasonNativeStartFailed
	var fb *FallbackError
	if errors.As(err, &fb) {
		reason = fb.Reason
		if !fb.Allowed {
			return nil, WrapStageError("", apperr.Wrap(apperr.CodeUpstream, 502,
				"native cannot handle this source and ffmpeg would decode it incorrectly", err))
		}
	}
	if strategy == StrategyNative {
		return nil, WrapStageError("", apperr.Wrap(apperr.CodeUpstream, 502,
			"engine=native but the source cannot be served natively", err))
	}
	if ShouldPreventFFmpegFallback(err) {
		return nil, WrapStageError("", err)
	}
	if len(collectedKeys) > 0 {
		req.Keys = mergeKeyPairs(req.Keys, collectedKeys)
	}

	a.log.Info("falling back to ffmpeg", "channel", req.ChannelID, "reason", reason, "err", err)
	return a.startFFmpeg(ctx, req, reason)
}

func mergeKeyPairs(base, extra []config.KeyPair) []config.KeyPair {
	out := make([]config.KeyPair, 0, len(base)+len(extra))
	seen := make(map[string]int, len(base)+len(extra))
	for _, p := range base {
		nk := config.NormalizeKID(p.KID)
		seen[nk] = len(out)
		out = append(out, p)
	}
	for _, p := range extra {
		nk := config.NormalizeKID(p.KID)
		if idx, ok := seen[nk]; ok {
			out[idx] = p
		} else {
			seen[nk] = len(out)
			out = append(out, p)
		}
	}
	return out
}

func (a *AdaptivePackager) startFFmpeg(ctx context.Context, req Request, reason string) (Job, error) {
	if mode := strings.ToLower(strings.TrimSpace(req.Selection.Subtitles.Mode)); mode == "prefer" || mode == "only" {
		return nil, apperr.New(apperr.CodeInvalid, 400, "the ffmpeg compatibility engine cannot honor an explicit subtitle selection")
	}
	if a.ffmpeg == nil {
		message := "ffmpeg compatibility engine is not available"
		if reason != "" {
			message = "source requires ffmpeg compatibility, but the ffmpeg engine is not available"
		}
		return nil, apperr.New(apperr.CodeUnavailable, 503, message)
	}
	job, err := a.ffmpeg.Start(ctx, cleanWorkDir(req, "ffmpeg"))
	if err != nil {
		return nil, err
	}
	if fj, ok := job.(*ffmpegJob); ok {
		fj.setFallback(reason)
	}
	return job, nil
}
func cleanWorkDir(req Request, engine string) Request {
	out := req
	out.WorkDir = filepath.Join(req.WorkDir, engine)
	_ = os.RemoveAll(out.WorkDir)
	return out
}
