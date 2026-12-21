package session_test

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/babywbx/kiln/modules/apperr"
	"github.com/babywbx/kiln/modules/config"
	"github.com/babywbx/kiln/modules/observe"
	"github.com/babywbx/kiln/modules/packager"
	"github.com/babywbx/kiln/modules/session"
)

type mutableCatalog struct {
	mu  sync.RWMutex
	cfg config.File
	ch  config.Channel
}

func (c *mutableCatalog) Config() config.File {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg
}

func (c *mutableCatalog) ActiveChannels() []config.Channel {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.ch.Disabled {
		return nil
	}
	return []config.Channel{c.ch}
}

func (c *mutableCatalog) Get(id string) (config.Channel, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.ch.ID == id && !c.ch.Disabled {
		return c.ch, true
	}
	return config.Channel{}, false
}

func (c *mutableCatalog) SourceURL(ch config.Channel) (string, error) {
	return ch.SourceURL, nil
}

func (c *mutableCatalog) Upstream(_ config.Channel) (config.Upstream, error) {
	return config.Upstream{}, nil
}

func (c *mutableCatalog) update(fn func(*config.Channel)) {
	c.mu.Lock()
	fn(&c.ch)
	c.mu.Unlock()
}

func TestMetadataOnlyReloadPreservesDASHGenerationAndMediaChangeReloads(t *testing.T) {
	t.Parallel()

	dataDir := t.TempDir()
	staleGen := filepath.Join(dataDir, "sessions", "channel-news", "0123456789abcdef01234567")
	foreignDir := filepath.Join(dataDir, "sessions", "channel-news", "operator-notes")
	if err := os.MkdirAll(foreignDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(staleGen, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staleGen, "leftover.m4s"), []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	keepOutside := filepath.Join(dataDir, "keep.txt")
	if err := os.WriteFile(keepOutside, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	cat := &mutableCatalog{
		cfg: config.File{Packager: config.Packager{AllowClearDASH: true}},
		ch: config.Channel{
			ID:        "channel-news",
			Title:     "News Channel",
			Group:     "General",
			Ingress:   "dash",
			SourceURL: "https://origin.example.com/news.mpd",
			OnDemand:  true,
		},
	}

	firstJob := newFakeJob()
	secondJob := newFakeJob()
	eng := &fakePackager{results: []startResult{
		{job: firstJob},
		{job: secondJob},
	}}
	obs := observe.New()
	mgr := session.NewManager(cat, nil, obs, dataDir, config.FFmpeg{}, nil, nil, nil)
	mgr.SetPackager(eng)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr.Start(ctx)
	defer mgr.Shutdown()

	if _, err := os.Stat(staleGen); !os.IsNotExist(err) {
		t.Fatalf("expected startup sweep to remove stale session dir, err=%v", err)
	}
	if _, err := os.Stat(keepOutside); err != nil {
		t.Fatalf("startup sweep touched file outside sessions/: %v", err)
	}
	if _, err := os.Stat(foreignDir); err != nil {
		t.Fatalf("startup sweep removed a directory it did not create: %v", err)
	}

	sess, err := mgr.Acquire("channel-news")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	_, genBefore := sess.PublicationSnapshot()
	if eng.startCount() != 1 {
		t.Fatalf("starts = %d, want 1", eng.startCount())
	}

	cat.update(func(ch *config.Channel) {
		ch.Title = "Updated News Channel"
		ch.Group = "Featured"
		ch.LogoURL = "https://cdn.example.com/logo.png"
		ch.EPGID = "news-1"
		ch.MaxViewers = 5
		ch.IdleTimeoutSec = 180
	})
	if !mgr.ReloadChannel("channel-news") {
		t.Fatal("ReloadChannel returned false on active session")
	}
	_, genAfterMeta := sess.PublicationSnapshot()
	if genAfterMeta != genBefore {
		t.Fatalf("metadata-only edit changed DASH generation from %s to %s", genBefore, genAfterMeta)
	}
	if eng.startCount() != 1 {
		t.Fatalf("metadata-only edit triggered DASH packager restart (starts=%d)", eng.startCount())
	}
	updatedCh, _, _, _ := sess.SourceSnapshot()
	if updatedCh.Title != "Updated News Channel" || updatedCh.MaxViewers != 5 {
		t.Fatalf("in-place metadata update not applied: %+v", updatedCh)
	}

	cat.update(func(ch *config.Channel) {
		ch.SourceURL = "https://origin.example.com/news-v2.mpd"
	})
	if !mgr.ReloadChannel("channel-news") {
		t.Fatal("ReloadChannel returned false on media source change")
	}
	eventually(t, func() bool {
		_, g := sess.PublicationSnapshot()
		return g != genBefore
	})
	if eng.startCount() != 2 {
		t.Fatalf("media change starts = %d, want 2", eng.startCount())
	}
}

func TestSessionSweepSkipsDirectoryContainingDataDir(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	victim := filepath.Join(dataDir, "0123456789abcdef01234567")
	if err := os.MkdirAll(victim, 0o750); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KILN_SESSION_DIR", root)
	cat := &mutableCatalog{cfg: config.File{Packager: config.Packager{AllowClearDASH: true}}}
	mgr := session.NewManager(cat, nil, observe.New(), dataDir, config.FFmpeg{}, nil, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr.Start(ctx)
	defer mgr.Shutdown()
	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("sweep removed data under the data dir: %v", err)
	}
}

func TestRestartChannelMediaBypassesMetadataFastPath(t *testing.T) {
	t.Parallel()
	cat := &mutableCatalog{
		cfg: config.File{Packager: config.Packager{AllowClearDASH: true}},
		ch: config.Channel{
			ID:        "channel-news",
			Ingress:   "dash",
			SourceURL: "https://origin.example.com/news.mpd",
			OnDemand:  true,
		},
	}
	eng := &fakePackager{results: []startResult{{job: newFakeJob()}, {job: newFakeJob()}}}
	mgr := session.NewManager(cat, nil, observe.New(), t.TempDir(), config.FFmpeg{}, nil, nil, nil)
	mgr.SetPackager(eng)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr.Start(ctx)
	defer mgr.Shutdown()
	sess, err := mgr.Acquire("channel-news")
	if err != nil {
		t.Fatal(err)
	}
	_, genBefore := sess.PublicationSnapshot()
	if !mgr.RestartChannelMedia("channel-news") {
		t.Fatal("RestartChannelMedia returned false on active session")
	}
	eventually(t, func() bool {
		_, g := sess.PublicationSnapshot()
		return g != genBefore
	})
	if eng.startCount() != 2 {
		t.Fatalf("forced restart starts = %d, want 2", eng.startCount())
	}
}

func TestStructuredFailureRecordedOnStartFailure(t *testing.T) {
	t.Parallel()

	cat := &mutableCatalog{
		cfg: config.File{Packager: config.Packager{AllowClearDASH: true}},
		ch: config.Channel{
			ID:        "channel-auth",
			Ingress:   "dash",
			SourceURL: "https://origin.example.com/protected.mpd",
			OnDemand:  true,
		},
	}
	eng := &fakePackager{results: []startResult{{
		err: packager.WrapStageError(packager.StageManifestFetch,
			apperr.NewUpstreamStatus(http.StatusForbidden, "upstream status 403")),
	}}}
	obs := observe.New()
	mgr := session.NewManager(cat, nil, obs, t.TempDir(), config.FFmpeg{}, nil, nil, nil)
	mgr.SetPackager(eng)
	defer mgr.Shutdown()

	if _, err := mgr.Acquire("channel-auth"); err == nil {
		t.Fatal("expected start failure")
	}
	snap := obs.Snapshot()
	if len(snap.Sessions) != 1 {
		t.Fatalf("sessions = %+v", snap.Sessions)
	}
	st := snap.Sessions[0]
	if st.FailureStage != packager.StageManifestFetch || st.FailureCategory != packager.CategoryAuthRejected || st.UpstreamStatus != 403 {
		t.Fatalf("unexpected failure classification: %+v", st)
	}
	if len(snap.Failures) != 1 || snap.Failures[0].Count != 1 {
		t.Fatalf("unexpected failure counters: %+v", snap.Failures)
	}
}
