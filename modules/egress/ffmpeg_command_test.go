package egress

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/babywbx/kiln/modules/config"
)

func TestBuildPackagerArgs(t *testing.T) {
	t.Parallel()
	const testKey = "00112233445566778899aabbccddeeff"

	tests := []struct {
		name          string
		opt           DashOptions
		attempt       func(work string) packAttempt
		wantWhitelist string
		wantContains  []string
		wantAbsent    []string
	}{
		{
			name: "epoch microsecond start number and local whitelist",
			opt:  DashOptions{HLSTime: 2, HLSListSize: 6},
			attempt: func(string) packAttempt {
				return packAttempt{input: "input.mpd", vMap: "0:v:0", aMap: "0:a:0?"}
			},
			wantWhitelist: "file,crypto",
			wantContains:  []string{"-hls_start_number_source\x00epoch_us"},
		},
		{
			name: "forces guarded network proxy",
			opt:  DashOptions{HLSTime: 2, HLSListSize: 6, SourceURL: "https://media.example/live.mpd"},
			attempt: func(string) packAttempt {
				return packAttempt{
					input:    "https://media.example/live.mpd",
					vMap:     "0:v:0",
					aMap:     "0:a:0?",
					network:  true,
					proxyURL: "http://kiln:secret@127.0.0.1:1234",
					headers:  map[string]string{"Authorization": "Bearer secret"},
				}
			},
			wantContains: []string{
				"-protocol_whitelist\x00file,http,https,tcp,tls,crypto,httpproxy",
				"-max_redirects\x000",
				"-http_proxy\x00http://kiln:secret@127.0.0.1:1234",
				"-headers\x00Authorization: Bearer secret\r\n",
			},
		},
		{
			name: "allows redirects for insecure upgrade",
			opt:  DashOptions{HLSTime: 2, HLSListSize: 6, UpgradeInsecureRedirects: true},
			attempt: func(string) packAttempt {
				return packAttempt{input: "https://media.example/live.mpd", vMap: "0:v:0", aMap: "0:a:0?", network: true}
			},
			wantContains: []string{"-max_redirects\x008"},
		},
		{
			name: "keeps HTTP options off a file input",
			opt:  DashOptions{HLSTime: 2, HLSListSize: 6, UserAgent: "Kiln/1", SourceURL: "https://media.example/live.mpd"},
			attempt: func(work string) packAttempt {
				return packAttempt{
					input:    filepath.Join(work, "input.mpd"),
					vMap:     "0:v:0",
					aMap:     "0:a:0?",
					network:  true,
					proxyURL: "http://127.0.0.1:1234",
					headers:  map[string]string{"Authorization": "Bearer secret"},
				}
			},
			wantContains: []string{"-protocol_whitelist\x00file,http,https,tcp,tls,crypto,httpproxy"},
			wantAbsent:   []string{"-max_redirects", "-reconnect", "-http_proxy", "-user_agent", "-headers"},
		},
		{
			name: "injects low-memory demux and mux bounds",
			opt:  DashOptions{HLSTime: 2, HLSListSize: 6, LowMemory: true},
			attempt: func(string) packAttempt {
				return packAttempt{input: "input.mpd", vMap: "0:v:0", aMap: "0:a:0?"}
			},
			wantContains: []string{
				"-threads\x001",
				"-probesize\x001048576",
				"-analyzeduration\x002000000",
				"-max_muxing_queue_size\x00256",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			work := t.TempDir()
			args := buildPackagerArgs(
				tc.opt,
				tc.attempt(work),
				testKey,
				filepath.Join(work, "index.m3u8"),
				filepath.Join(work, "seg_%05d.ts"),
			)
			joined := strings.Join(args, "\x00")
			if tc.wantWhitelist != "" {
				for i, arg := range args {
					if arg == "-protocol_whitelist" && (i+1 >= len(args) || args[i+1] != tc.wantWhitelist) {
						t.Fatalf("protocol whitelist = %q, want %q", args, tc.wantWhitelist)
					}
				}
			}
			for _, want := range tc.wantContains {
				if !strings.Contains(joined, want) {
					t.Fatalf("args missing %q: %q", want, args)
				}
			}
			for _, rejected := range tc.wantAbsent {
				if strings.Contains(joined, rejected) {
					t.Fatalf("%s unexpectedly present in args: %q", rejected, args)
				}
			}
		})
	}
}

func TestCanUpgradeFFmpegHTTPRedirects(t *testing.T) {
	if !canUpgradeFFmpegHTTPRedirects(`<MPD xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"><BaseURL>https://cdn.example/live/</BaseURL></MPD>`) {
		t.Fatal("HTTPS-only MPD rejected redirect upgrades")
	}
	if canUpgradeFFmpegHTTPRedirects(`<MPD><BaseURL>http://cdn.example/live/</BaseURL></MPD>`) {
		t.Fatal("explicit HTTP media URL accepted redirect upgrades")
	}
}

func TestPlanFFmpegCommand(t *testing.T) {
	t.Parallel()

	t.Run("native", func(t *testing.T) {
		t.Parallel()
		args := []string{"-i", "https://example.test/live.mpd", "out.m3u8"}
		proxyEnv := []string{"HTTPS_PROXY=http://127.0.0.1:7890"}
		plan, err := planFFmpegCommand(DashOptions{
			Binary: "ffmpeg", FFmpegMode: config.FFmpegModeNative,
		}, t.TempDir(), args, proxyEnv, "")
		if err != nil {
			t.Fatal(err)
		}
		if plan.executable != "ffmpeg" || !slices.Equal(plan.args, args) {
			t.Fatalf("native plan: %+v", plan)
		}
		if !slices.Equal(plan.env, proxyEnv) || plan.containerName != "" {
			t.Fatalf("native environment: %+v", plan)
		}
	})

	t.Run("docker", func(t *testing.T) {
		t.Parallel()
		work := t.TempDir()
		input := filepath.Join(work, "input.mpd")
		output := filepath.Join(work, "index.m3u8")
		plan, err := planFFmpegCommand(DashOptions{
			FFmpegMode:  config.FFmpegModeDocker,
			DockerImage: "kiln:test",
		}, work, []string{"-i", input, output}, []string{
			"HTTP_PROXY=http://host.docker.internal:7890",
		}, "kiln-ff-test")
		if err != nil {
			t.Fatal(err)
		}
		if plan.executable != "docker" || plan.containerName != "kiln-ff-test" {
			t.Fatalf("docker plan: %+v", plan)
		}
		joined := strings.Join(plan.args, "\x00")
		for _, want := range []string{
			"run", "--rm", "--name", "kiln-ff-test",
			"--add-host", "host.docker.internal:host-gateway",
			"--entrypoint", "/usr/local/bin/ffmpeg",
			"type=bind,source=" + work + ",target=/work",
			"HTTP_PROXY=http://host.docker.internal:7890",
			"kiln:test", "/work/input.mpd", "/work/index.m3u8",
		} {
			if !strings.Contains(joined, want) {
				t.Fatalf("docker args missing %q: %q", want, plan.args)
			}
		}
		if len(plan.env) != 0 {
			t.Fatalf("proxy environment must be passed through docker -e: %q", plan.env)
		}
	})
}
