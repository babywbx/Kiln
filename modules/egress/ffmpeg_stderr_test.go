package egress

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestPackagerBoundsStderrAndPreservesFinalError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake packager is a shell script")
	}
	work := t.TempDir()
	binary := filepath.Join(work, "fake-ffmpeg")
	script := `#!/bin/sh
dd if=/dev/zero bs=1024 count=4096 >&2 2>/dev/null || exit 2
echo "final packager error" >&2
exit 1
`
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	opt := DashOptions{Binary: binary, WorkDir: work}
	if _, err := startPackager(ctx, opt, slog.New(slog.DiscardHandler), work, "", packAttempt{}, ""); err == nil {
		t.Fatal("packager unexpectedly started")
	}
	log, err := os.ReadFile(filepath.Join(work, "ffmpeg.stderr.log"))
	if err != nil {
		t.Fatal(err)
	}
	if len(log) > 1<<20 || !bytes.HasSuffix(log, []byte("final packager error\n")) {
		t.Fatalf("stderr log size = %d, want at most 1 MiB ending with the final error", len(log))
	}
}

func TestPackagerTimeoutWhileWritingStderr(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "ffmpeg.stderr.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sink := &ffmpegStderr{file: f}
	chunk := bytes.Repeat([]byte("x"), 2048)
	if _, err := sink.Write(chunk); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 512 {
			if _, err := sink.Write(chunk); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	want := "timeout waiting for hls playlist: " + strings.Repeat("x", 2000)
	for range 50 {
		if err := waitPlaylistReady(t.Context(), &DashJob{}, "", 0, sink); err == nil || err.Error() != want {
			t.Error("timeout did not include the latest 2000 bytes")
			break
		}
	}
	<-done
	if got := sink.recent.Len(); got != ffmpegTailSize {
		t.Fatalf("retained stderr bytes = %d, want %d", got, ffmpegTailSize)
	}
}

func TestFFmpegStderrRetainsTailAcrossRollover(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "ffmpeg.stderr.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sink := &ffmpegStderr{file: f}
	prefix := bytes.Repeat([]byte("x"), ffmpegLogLimit+1)
	for _, p := range [][]byte{prefix, []byte("final error\n")} {
		if n, err := sink.Write(p); err != nil || n != len(p) {
			t.Fatalf("write = %d, %v, want %d, nil", n, err, len(p))
		}
		if st, err := f.Stat(); err != nil || st.Size() > ffmpegLogLimit {
			t.Fatalf("stderr log exceeded its limit or stat failed: %v", err)
		}
	}
	want := strings.Repeat("x", 2000-len("final error")) + "final error"
	log, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	if sink.tail() != want || !bytes.HasSuffix(log, []byte(want+"\n")) {
		t.Fatal("stderr rollover lost the latest diagnostic context")
	}
}
