package packager

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/babywbx/kiln/modules/apperr"
	"github.com/babywbx/kiln/modules/config"
	"github.com/babywbx/kiln/modules/packager/cmaf"
	"github.com/babywbx/kiln/modules/packager/mpd"
)

func TestFrozenTimelineDoesNotLoopForeverAndEndsPublication(t *testing.T) {
	t.Parallel()

	origin := newLiveOrigin(t)
	clock := newClock()
	n, err := StartNative(context.Background(), Options{
		ManifestURL:   entryURL,
		Dir:           t.TempDir(),
		Keys:          keys(t),
		Fetcher:       origin,
		StartSegments: 3,
		PlaylistSize:  10,
		ReanchorAfter: 30 * time.Second,
		StallTimeout:  120 * time.Second,
		Now:           clock.now,
	})
	if err != nil {
		t.Fatalf("StartNative: %v", err)
	}
	t.Cleanup(func() { _ = n.Stop() })
	n.cancel()
	<-n.done

	initialPublished := n.Stats().SegmentsPublished

	clock.advance(35 * time.Second)
	n.lastManifestOK = clock.now()
	if err := n.advance(context.Background(), parseManifest(t, origin)); err != nil {
		t.Fatalf("first reanchor advance: %v", err)
	}
	afterFirstReanchor := n.Stats().SegmentsPublished
	if n.Reanchors() == 0 {
		t.Fatal("expected initial no_progress reanchor")
	}

	for range 3 {
		clock.advance(35 * time.Second)
		n.lastManifestOK = clock.now()
		if err := n.advance(context.Background(), parseManifest(t, origin)); err != nil {
			t.Fatalf("frozen advance: %v", err)
		}
	}
	if got := n.Stats().SegmentsPublished; got != afterFirstReanchor {
		t.Fatalf("frozen timeline kept re-publishing old segments: initial=%d afterFirst=%d now=%d",
			initialPublished, afterFirstReanchor, got)
	}

	stallErr := n.checkStalled()
	if stallErr == nil {
		t.Fatal("expected checkStalled to fail on permanently frozen timeline")
	}
	stage, category, _ := ClassifyError("", stallErr)
	if stage != StageTimelineStall || category != CategoryStalledUpstream {
		t.Fatalf("classified = (%q, %q), want (%q, %q)", stage, category, StageTimelineStall, CategoryStalledUpstream)
	}
}

func TestBrokenMediaWithReanchorShorterThanStallEndsPublication(t *testing.T) {
	t.Parallel()

	base := newLiveOrigin(t)
	base.updatePeriod = "PT0.01S"
	origin := &failingMediaOrigin{liveOrigin: base}
	clock := newClock()
	n, err := StartNative(context.Background(), Options{
		ManifestURL:   entryURL,
		Dir:           t.TempDir(),
		Keys:          keys(t),
		Fetcher:       origin,
		StartSegments: 3,
		PlaylistSize:  10,
		ReanchorAfter: 15 * time.Millisecond,
		StallTimeout:  60 * time.Millisecond,
		Now:           clock.now,
	})
	if err != nil {
		t.Fatalf("StartNative: %v", err)
	}
	t.Cleanup(func() { _ = n.Stop() })

	origin.failMedia()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 8 {
			select {
			case <-n.Done():
				return
			default:
			}
			origin.grow(1)
			clock.advance(20 * time.Millisecond)
			time.Sleep(12 * time.Millisecond)
		}
	}()

	select {
	case <-n.Done():
		if n.Err() == nil {
			t.Fatal("expected non-nil stall error")
		}
	case <-time.After(2500 * time.Millisecond):
		t.Fatal("reanchor reset progress and starved checkStalled")
	}
	<-done
}

type authRotatingOrigin struct {
	*liveOrigin
	validToken atomic.Pointer[string]
	activeTok  atomic.Pointer[string]
}

func (o *authRotatingOrigin) UpdateCredentials(_, _ string, headers map[string]string) {
	tok := headers["Authorization"]
	o.activeTok.Store(&tok)
}

func (o *authRotatingOrigin) checkAuth() error {
	want := o.validToken.Load()
	got := o.activeTok.Load()
	if want != nil && (got == nil || *got != *want) {
		return apperr.NewUpstreamStatus(http.StatusForbidden, "upstream status 403")
	}
	return nil
}

func (o *authRotatingOrigin) Fetch(ctx context.Context, u string) ([]byte, string, error) {
	if err := o.checkAuth(); err != nil {
		return nil, "", err
	}
	return o.liveOrigin.Fetch(ctx, u)
}

func TestDynamicKeyResolutionStartupMetricsAnd403AuthRefresh(t *testing.T) {
	t.Parallel()

	base := newLiveOrigin(t)
	clock := newClock()
	fixtureKeys := keys(t)
	var firstFixtureKeyHex string
	for _, rawKey := range fixtureKeys {
		const hexDigits = "0123456789abcdef"
		buf := make([]byte, len(rawKey)*2)
		for i, b := range rawKey {
			buf[i*2] = hexDigits[b>>4]
			buf[i*2+1] = hexDigits[b&0x0f]
		}
		firstFixtureKeyHex = string(buf)
		break
	}

	tok1 := "Bearer token-1"
	tok2 := "Bearer token-2"
	origin := &authRotatingOrigin{liveOrigin: base}
	origin.validToken.Store(&tok1)
	origin.activeTok.Store(&tok1)

	var keyCalls atomic.Int32
	var authCalls atomic.Int32

	n, err := StartNative(context.Background(), Options{
		ManifestURL:     entryURL,
		Dir:             t.TempDir(),
		Keys:            cmaf.KeySet{},
		Fetcher:         origin,
		StartSegments:   2,
		PlaylistSize:    8,
		SourceResolveMS: 4,
		Now:             clock.now,
		RefreshSource: func(_ context.Context, _ string) (ResolvedAuth, error) {
			authCalls.Add(1)
			return ResolvedAuth{
				SourceURL: entryURL,
				Headers:   map[string]string{"Authorization": tok2},
			}, nil
		},
		ResolveKeys: func(_ context.Context, _ string, kids []string, _ []mpd.ProtectionInfo) ([]config.KeyPair, error) {
			keyCalls.Add(1)
			out := make([]config.KeyPair, 0, len(kids))
			for _, kid := range kids {
				out = append(out, config.KeyPair{
					KID: kid,
					Key: firstFixtureKeyHex,
				})
			}
			return out, nil
		},
	})
	if err != nil {
		t.Fatalf("StartNative with dynamic key resolver: %v", err)
	}
	t.Cleanup(func() { _ = n.Stop() })

	st := n.Stats()
	if keyCalls.Load() == 0 || st.DynamicKeys == 0 {
		t.Fatalf("expected dynamic keys to be resolved, keyCalls=%d dynamicKeys=%d", keyCalls.Load(), st.DynamicKeys)
	}
	if st.FirstPlayableMS < 4 {
		t.Fatalf("expected FirstPlayableMS >= SourceResolveMS(4), got %d", st.FirstPlayableMS)
	}

	origin.validToken.Store(&tok2)
	origin.grow(2)
	clock.advance(4 * time.Second)
	pres, err := n.refreshManifest(context.Background())
	if err != nil {
		t.Fatalf("refreshManifest should recover via RefreshSource on 403: %v", err)
	}
	if err := n.advance(context.Background(), pres); err != nil {
		t.Fatalf("advance after 403 recovery: %v", err)
	}
	if authCalls.Load() == 0 || n.Stats().AuthRefreshes == 0 {
		t.Fatalf("expected auth refresh counter > 0, calls=%d stat=%d", authCalls.Load(), n.Stats().AuthRefreshes)
	}
}

type authFallbackSpyPackager struct {
	called atomic.Int32
}

func (s *authFallbackSpyPackager) Start(_ context.Context, _ Request) (Job, error) {
	s.called.Add(1)
	return nil, errors.New("ffmpeg should not be called")
}

type reject403Fetcher struct{}

func (reject403Fetcher) Fetch(_ context.Context, _ string) ([]byte, string, error) {
	return nil, "", apperr.NewUpstreamStatus(http.StatusForbidden, "upstream status 403")
}

func TestAdaptivePackagerBlocksFFmpegFallbackOnAuthRejected(t *testing.T) {
	t.Parallel()

	native := NewNativeAdapter(func(_ Request) Fetcher { return reject403Fetcher{} }, 6, 10*time.Second)
	ffSpy := &authFallbackSpyPackager{}
	adaptive := NewAdaptivePackager(native, ffSpy, nil)

	_, err := adaptive.Start(context.Background(), Request{
		ChannelID:  "channel-news",
		SourceURL:  "https://origin.example.com/live.mpd",
		AllowClear: true,
		WorkDir:    t.TempDir(),
		Engine:     StrategyAuto,
	})
	if err == nil {
		t.Fatal("expected error on 403")
	}
	if ffSpy.called.Load() != 0 {
		t.Fatalf("ffmpeg fallback was invoked %d times on 403 auth rejection", ffSpy.called.Load())
	}
	stage, cat, status := ClassifyError("", err)
	if stage != StageManifestFetch || cat != CategoryAuthRejected || status != http.StatusForbidden {
		t.Fatalf("classified = (%q, %q, %d), want (%q, %q, 403)", stage, cat, status, StageManifestFetch, CategoryAuthRejected)
	}
}

type protectedExtraOrigin struct {
	*liveOrigin
}

func (o *protectedExtraOrigin) Fetch(ctx context.Context, url string) ([]byte, string, error) {
	body, final, err := o.liveOrigin.Fetch(ctx, url)
	if err != nil || !strings.Contains(url, "stream.mpd") {
		return body, final, err
	}
	text := strings.Replace(string(body), `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011"`,
		`<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" xmlns:cenc="urn:mpeg:cenc:2013"`, 1)
	marker := `lang="eng">
      <ContentProtection schemeIdUri="urn:mpeg:dash:mp4protection:2011" value="cenc"/>`
	text = strings.Replace(text, marker, `lang="eng">
      <ContentProtection schemeIdUri="urn:mpeg:dash:mp4protection:2011" value="cenc" cenc:default_KID="99999999-9999-9999-9999-999999999999"/>`, 1)
	return []byte(text), final, nil
}

func TestStartIgnoresKeysOfSkippedRenditions(t *testing.T) {
	t.Parallel()

	base := newLiveOrigin(t)
	base.audios = append(base.audios, audioSet{prefix: "x", lang: "eng", reps: []audioRep{{id: "x0", bandwidth: 192000, codecs: "ec-3"}}})
	origin := &protectedExtraOrigin{liveOrigin: base}
	known := keys(t)
	clock := newClock()
	var askedForUnknown atomic.Bool
	n, err := StartNative(context.Background(), Options{
		Now:           clock.now,
		ManifestURL:   entryURL,
		Dir:           t.TempDir(),
		Keys:          known,
		Fetcher:       origin,
		StartSegments: 2,
		PlaylistSize:  10,
		ResolveKeys: func(_ context.Context, _ string, kids []string, _ []mpd.ProtectionInfo) ([]config.KeyPair, error) {
			for _, kid := range kids {
				if _, ok := known[kid]; !ok {
					askedForUnknown.Store(true)
					return nil, errors.New("missing decryption key for KID " + kid)
				}
			}
			return nil, nil
		},
	})
	if err != nil {
		t.Fatalf("StartNative failed because of a skipped rendition: %v", err)
	}
	t.Cleanup(func() { _ = n.Stop() })
	if askedForUnknown.Load() {
		t.Fatal("key resolution was requested for a rendition the planner skipped")
	}
}

type flakyManifestOrigin struct {
	*liveOrigin
	down atomic.Bool
}

func (o *flakyManifestOrigin) Fetch(ctx context.Context, url string) ([]byte, string, error) {
	if o.down.Load() && strings.Contains(url, "stream.mpd") {
		return nil, "", apperr.NewUpstreamStatus(http.StatusServiceUnavailable, "upstream status 503")
	}
	return o.liveOrigin.Fetch(ctx, url)
}

func TestPersistentManifestFailureEndsPublication(t *testing.T) {
	t.Parallel()

	base := newLiveOrigin(t)
	base.updatePeriod = "PT0.01S"
	origin := &flakyManifestOrigin{liveOrigin: base}
	clock := newClock()
	n, err := StartNative(context.Background(), Options{
		ManifestURL:   entryURL,
		Dir:           t.TempDir(),
		Keys:          keys(t),
		Fetcher:       origin,
		StartSegments: 2,
		PlaylistSize:  10,
		StallTimeout:  time.Minute,
		Now:           clock.now,
		RefreshSource: func(context.Context, string) (ResolvedAuth, error) {
			return ResolvedAuth{}, nil
		},
	})
	if err != nil {
		t.Fatalf("StartNative: %v", err)
	}
	t.Cleanup(func() { _ = n.Stop() })

	origin.down.Store(true)
	deadline := time.Now().Add(5 * time.Second)
	for n.Stats().ManifestErrs == 0 {
		if time.Now().After(deadline) {
			t.Fatal("manifest refresh never failed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	clock.advance(2 * time.Minute)
	select {
	case <-n.Done():
		stage, _, _ := ClassifyError("", n.Err())
		if stage != StageManifestRefresh {
			t.Fatalf("stage = %q, want %q (err=%v)", stage, StageManifestRefresh, n.Err())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("publication kept running while the manifest could not be refreshed")
	}
}

type multiPeriodOrigin struct {
	*liveOrigin
}

func (o *multiPeriodOrigin) Fetch(ctx context.Context, url string) ([]byte, string, error) {
	body, final, err := o.liveOrigin.Fetch(ctx, url)
	if err != nil || !strings.Contains(url, "stream.mpd") {
		return body, final, err
	}
	text := strings.Replace(string(body), `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011"`,
		`<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" xmlns:cenc="urn:mpeg:cenc:2013"`, 1)
	text = strings.Replace(text, `value="cenc"/>`,
		`value="cenc" cenc:default_KID="99999999-9999-9999-9999-999999999999"/>`, 1)
	start := strings.Index(text, "<Period")
	end := strings.Index(text, "</Period>") + len("</Period>")
	second := strings.Replace(text[start:end], `<Period id="0" start="PT0S">`, `<Period id="1" start="PT3600S">`, 1)
	text = text[:end] + "\n  " + second + text[end:]
	return []byte(text), final, nil
}

func TestFFmpegKeyLookupCarriesManifestProtections(t *testing.T) {
	t.Parallel()

	origin := &multiPeriodOrigin{liveOrigin: newLiveOrigin(t)}
	manifest, _, err := origin.Fetch(context.Background(), entryURL)
	if err != nil {
		t.Fatal(err)
	}
	var gotKIDs []string
	var gotProtections int
	lookup := manifestKeyLookup(func(_ context.Context, _ string, kids []string, protections []mpd.ProtectionInfo) ([]config.KeyPair, error) {
		gotKIDs = kids
		gotProtections = len(protections)
		return []config.KeyPair{{KID: kids[0], Key: "00112233445566778899aabbccddeeff"}}, nil
	})
	pairs, err := lookup(context.Background(), []string{"99999999999999999999999999999999"}, manifest, entryURL)
	if err != nil || len(pairs) != 1 {
		t.Fatalf("lookup = %v, %v", pairs, err)
	}
	if len(gotKIDs) != 1 || gotProtections == 0 {
		t.Fatalf("resolver saw kids=%v protections=%d", gotKIDs, gotProtections)
	}
	if manifestKeyLookup(nil) != nil {
		t.Fatal("nil resolver must not produce a lookup")
	}

	_, err = StartNative(context.Background(), Options{
		ManifestURL:   entryURL,
		Dir:           t.TempDir(),
		Keys:          cmaf.KeySet{},
		Fetcher:       origin,
		StartSegments: 2,
		PlaylistSize:  10,
		Now:           newClock().now,
	})
	var fb *FallbackError
	if !errors.As(err, &fb) || !fb.Allowed {
		t.Fatalf("expected an allowed fallback for a multi-period manifest, got %v", err)
	}
}
