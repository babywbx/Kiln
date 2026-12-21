package packager

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/babywbx/kiln/modules/apperr"
	"github.com/babywbx/kiln/modules/config"
	"github.com/babywbx/kiln/modules/packager/hls"
	"github.com/babywbx/kiln/modules/packager/mpd"
	"github.com/babywbx/kiln/modules/resolver"
)

type chaosTransientAndAuthOrigin struct {
	*liveOrigin
	authGeneration atomic.Int32
	clientGen      atomic.Int32
	inject429Once  atomic.Bool
}

func (o *chaosTransientAndAuthOrigin) UpdateCredentials(_, _ string, headers map[string]string) {
	if headers["X-Gen"] == "2" {
		o.clientGen.Store(2)
	}
}

func (o *chaosTransientAndAuthOrigin) Fetch(ctx context.Context, u string) ([]byte, string, error) {
	if strings.HasSuffix(u, ".mpd") && o.inject429Once.CompareAndSwap(true, false) {
		return nil, "", apperr.NewUpstreamStatus(http.StatusTooManyRequests, "upstream 429 rate limit")
	}
	if o.authGeneration.Load() > o.clientGen.Load() {
		return nil, "", apperr.NewUpstreamStatus(http.StatusForbidden, "upstream 403 expired")
	}
	return o.liveOrigin.Fetch(ctx, u)
}

func TestChaosConcurrentReadersDynamicKeySingleflightAndKeysFileHotReload(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	keysPath := filepath.Join(dir, "live.keys")
	const initialStaticKID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const initialStaticKey = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if err := os.WriteFile(keysPath, []byte(initialStaticKID+":"+initialStaticKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	resSvc := resolver.New(resolver.Options{
		KeysFile: keysPath,
	})
	t.Cleanup(resSvc.Close)

	fixtureMap := keys(t)
	var realKID, realKeyHex string
	for k, rawKey := range fixtureMap {
		realKID = k
		const hexDigits = "0123456789abcdef"
		buf := make([]byte, len(rawKey)*2)
		for i, b := range rawKey {
			buf[i*2] = hexDigits[b>>4]
			buf[i*2+1] = hexDigits[b&0x0f]
		}
		realKeyHex = string(buf)
		break
	}

	var keyResolveCalls atomic.Int32
	var refreshCalls atomic.Int32

	base := newLiveOrigin(t)
	base.updatePeriod = "PT0.015S"
	origin := &chaosTransientAndAuthOrigin{liveOrigin: base}
	origin.authGeneration.Store(1)
	origin.clientGen.Store(1)
	clock := newClock()

	n, err := StartNative(context.Background(), Options{
		ManifestURL:     entryURL,
		Dir:             filepath.Join(dir, "out"),
		Fetcher:         origin,
		StartSegments:   3,
		PlaylistSize:    8,
		LLHLS:           true,
		PartTarget:      500 * time.Millisecond,
		ManifestRetries: 2,
		Now:             clock.now,
		ResolveKeys: func(_ context.Context, _ string, kids []string, _ []mpd.ProtectionInfo) ([]config.KeyPair, error) {
			keyResolveCalls.Add(1)
			out := make([]config.KeyPair, 0, len(kids))
			for _, kid := range kids {
				if config.NormalizeKID(kid) == config.NormalizeKID(realKID) {
					out = append(out, config.KeyPair{KID: config.NormalizeKID(realKID), Key: realKeyHex})
				}
			}
			return out, nil
		},
		RefreshSource: func(_ context.Context, _ string) (ResolvedAuth, error) {
			refreshCalls.Add(1)
			return ResolvedAuth{SourceURL: entryURL, Headers: map[string]string{"X-Gen": "2"}}, nil
		},
	})
	if err != nil {
		t.Fatalf("StartNative with dynamic key resolution: %v", err)
	}
	t.Cleanup(func() { _ = n.Stop() })

	st := n.Stats()
	if st.FirstPlayableMS < 0 || st.DynamicKeys == 0 || keyResolveCalls.Load() == 0 {
		t.Fatalf("expected startup metrics and dynamic key lookup, got %+v", st)
	}

	pub := n.Publication()
	initialMaster, ok := pub.Playlist(hls.MasterName)
	if !ok || len(initialMaster) == 0 {
		t.Fatal("missing master playlist")
	}
	mediaName := ""
	for line := range strings.SplitSeq(string(initialMaster), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") && strings.HasSuffix(trimmed, ".m3u8") {
			mediaName = trimmed
			break
		}
	}
	if mediaName == "" {
		t.Fatalf("no media playlist found in master:\n%s", initialMaster)
	}
	stopReaders := make(chan struct{})
	var readerWG sync.WaitGroup
	var readerErrors atomic.Int32

	for range 64 {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
				}
				master, ok := pub.Playlist(hls.MasterName)
				if !ok || len(master) == 0 {
					readerErrors.Add(1)
					return
				}
				view, ok := pub.PlaylistWithOptions(mediaName, hls.PlaylistOptions{Skip: true})
				if !ok || len(view.Body) == 0 {
					readerErrors.Add(1)
					return
				}
				time.Sleep(time.Millisecond)
			}
		}()
	}

	origin.inject429Once.Store(true)
	origin.authGeneration.Store(2)

	for range 6 {
		origin.grow(1)
		clock.advance(2 * time.Second)
		time.Sleep(25 * time.Millisecond)
	}

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if n.Stats().AuthRefreshes > 0 && n.Stats().ManifestRefreshes >= 3 {
			break
		}
		origin.grow(1)
		clock.advance(2 * time.Second)
		time.Sleep(25 * time.Millisecond)
	}

	close(stopReaders)
	readerWG.Wait()

	if bad := readerErrors.Load(); bad != 0 {
		t.Fatalf("expected 0 concurrent reader errors during live LL-HLS advancement, got %d", bad)
	}
	if refreshCalls.Load() == 0 || n.Stats().AuthRefreshes == 0 {
		t.Fatalf("expected runtime 403 auth refresh to trigger, refreshCalls=%d stats=%+v", refreshCalls.Load(), n.Stats())
	}

	const hotReloadKID = "1234567890abcdef1234567890abcdef"
	const hotReloadKey = "fedcba0987654321fedcba0987654321"
	future := time.Now().Add(5 * time.Second)
	if err := os.WriteFile(keysPath, []byte(initialStaticKID+":"+initialStaticKey+"\n"+hotReloadKID+":"+hotReloadKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(keysPath, future, future); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond)

	allKeys := resSvc.AllKnownKeys()
	foundHotKey := false
	for _, pair := range allKeys {
		if pair.KID == hotReloadKID && pair.Key == hotReloadKey {
			foundHotKey = true
			break
		}
	}
	if !foundHotKey {
		t.Fatalf("expected keys_file mtime hot-reload to pick up new key without restart, got %+v", allKeys)
	}
}
