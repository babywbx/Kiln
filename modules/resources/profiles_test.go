package resources_test

import (
	"testing"

	"github.com/babywbx/kiln/modules/resources"
)

func TestResolveProfiles(t *testing.T) {
	t.Parallel()

	defaultAutoInput := resources.Inputs{
		Mode:              resources.ModeAuto,
		InflightBytes:     96 << 20,
		MaxSegmentBytes:   32 << 20,
		StartSegments:     3,
		PrefetchSegments:  3,
		EPGMaxConcurrency: 4,
		EPGMaxSourceBytes: 64 << 20,
	}

	tests := []struct {
		name   string
		lite   bool
		limits resources.Limits
		input  resources.Inputs
		want   resources.Plan
	}{
		{
			name:   "auto-compact",
			limits: resources.Limits{MemoryBytes: 192 << 20, CPUs: 2},
			input:  defaultAutoInput,
			want: resources.Plan{
				Mode: resources.ModeAuto, Profile: resources.ProfileCompact, Constrained: true,
				MemoryLimitMB: 48, InflightBytes: 32 << 20, MaxSegmentBytes: 20 << 20,
				StartSegments: 1, PrefetchSegments: 1, GCPercent: 75, DropFileCache: true,
				EPGMaxConcurrency: 1, EPGMaxSourceBytes: 4 << 20,
			},
		},
		{
			name:   "auto-balanced",
			limits: resources.Limits{MemoryBytes: 384 << 20, CPUs: 4},
			input:  defaultAutoInput,
			want: resources.Plan{
				Mode: resources.ModeAuto, Profile: resources.ProfileBalanced, Constrained: true,
				MemoryLimitMB: 96, InflightBytes: 48 << 20, MaxSegmentBytes: 32 << 20,
				StartSegments: 2, PrefetchSegments: 2, GCPercent: 100, DropFileCache: true,
				EPGMaxConcurrency: 1, EPGMaxSourceBytes: 4 << 20,
			},
		},
		{
			name:   "auto-standard",
			limits: resources.Limits{MemoryBytes: 768 << 20, CPUs: 4},
			input:  defaultAutoInput,
			want: resources.Plan{
				Mode: resources.ModeAuto, Profile: resources.ProfileStandard, Constrained: true,
				MemoryLimitMB: 192, InflightBytes: 64 << 20, MaxSegmentBytes: 32 << 20,
				StartSegments: 2, PrefetchSegments: 2, GCPercent: 100, DropFileCache: true,
				EPGMaxConcurrency: 1, EPGMaxSourceBytes: 6 << 20,
			},
		},
		{
			name:   "auto-large",
			limits: resources.Limits{MemoryBytes: 1 << 30, CPUs: 4},
			input:  defaultAutoInput,
			want: resources.Plan{
				Mode: resources.ModeAuto, Profile: resources.ProfileLarge, Constrained: false,
				MemoryLimitMB: 0, InflightBytes: 96 << 20, MaxSegmentBytes: 32 << 20,
				StartSegments: 3, PrefetchSegments: 3, GCPercent: 0, DropFileCache: false,
				EPGMaxConcurrency: 4, EPGMaxSourceBytes: 64 << 20,
			},
		},
		{
			name:   "constrained-always-compact",
			limits: resources.Limits{MemoryBytes: 64 << 30, CPUs: 16},
			input: resources.Inputs{
				Mode: resources.ModeConstrained, MemoryLimitMB: 256,
				InflightBytes: 96 << 20, MaxSegmentBytes: 32 << 20,
				StartSegments: 3, PrefetchSegments: 3,
				EPGMaxConcurrency: 4, EPGMaxSourceBytes: 64 << 20,
			},
			want: resources.Plan{
				Mode: resources.ModeConstrained, Profile: resources.ProfileCompact, Constrained: true,
				MemoryLimitMB: 48, InflightBytes: 32 << 20, MaxSegmentBytes: 20 << 20,
				StartSegments: 1, PrefetchSegments: 1, GCPercent: 75, DropFileCache: true,
				EPGMaxConcurrency: 1, EPGMaxSourceBytes: 4 << 20,
			},
		},
		{
			name:   "performance-keeps-configured",
			limits: resources.Limits{MemoryBytes: 128 << 20, CPUs: 1},
			input: resources.Inputs{
				Mode: resources.ModePerformance, MemoryLimitMB: 512,
				InflightBytes: 128 << 20, MaxSegmentBytes: 48 << 20,
				StartSegments: 4, PrefetchSegments: 5,
				EPGMaxConcurrency: 6, EPGMaxSourceBytes: 80 << 20,
			},
			want: resources.Plan{
				Mode: resources.ModePerformance, Profile: resources.ProfileConfigured, Constrained: false,
				MemoryLimitMB: 512, InflightBytes: 128 << 20, MaxSegmentBytes: 48 << 20,
				StartSegments: 4, PrefetchSegments: 5, GCPercent: 0, DropFileCache: false,
				EPGMaxConcurrency: 6, EPGMaxSourceBytes: 80 << 20,
			},
		},
		{
			name:   "auto-cpu-ceiling-after-memory-profile",
			limits: resources.Limits{MemoryBytes: 384 << 20, CPUs: 1},
			input:  defaultAutoInput,
			want: resources.Plan{
				Mode: resources.ModeAuto, Profile: resources.ProfileBalanced, Constrained: true,
				MemoryLimitMB: 96, InflightBytes: 48 << 20, MaxSegmentBytes: 32 << 20,
				StartSegments: 1, PrefetchSegments: 1, GCPercent: 100, DropFileCache: true,
				EPGMaxConcurrency: 1, EPGMaxSourceBytes: 4 << 20,
			},
		},
		{
			name:   "lite-fixed-profile",
			lite:   true,
			limits: resources.Limits{MemoryBytes: 64 << 30, CPUs: 16},
			input: resources.Inputs{
				Mode: resources.ModeAuto, InflightBytes: 96 << 20,
				MaxSegmentBytes: 32 << 20, StartSegments: 3, PrefetchSegments: 3,
			},
			want: resources.Plan{
				Mode: resources.ModeAuto, Profile: resources.ProfileLite, Constrained: true,
				MemoryLimitMB: 24, InflightBytes: 24 << 20, MaxSegmentBytes: 20 << 20,
				StartSegments: 1, PrefetchSegments: 1, GCPercent: 50, DropFileCache: true,
			},
		},
		{
			name:   "lower-positive-operator-limits-preserved",
			limits: resources.Limits{MemoryBytes: 192 << 20, CPUs: 1},
			input: resources.Inputs{
				Mode: resources.ModeAuto, MemoryLimitMB: 16,
				InflightBytes: 12 << 20, MaxSegmentBytes: 8 << 20,
				StartSegments: 1, PrefetchSegments: 1,
				EPGMaxConcurrency: 1, EPGMaxSourceBytes: 2 << 20,
			},
			want: resources.Plan{
				Mode: resources.ModeAuto, Profile: resources.ProfileCompact, Constrained: true,
				MemoryLimitMB: 16, InflightBytes: 12 << 20, MaxSegmentBytes: 8 << 20,
				StartSegments: 1, PrefetchSegments: 1, GCPercent: 75, DropFileCache: true,
				EPGMaxConcurrency: 1, EPGMaxSourceBytes: 2 << 20,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var got resources.Plan
			if tc.lite {
				got = resources.ResolveLite(tc.limits, tc.input)
			} else {
				got = resources.Resolve(tc.limits, tc.input)
			}
			if got != tc.want {
				t.Fatalf("plan = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestResolveAutoProfileBoundaries(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		memoryMiB int64
		profile   resources.Profile
		dropCache bool
	}{
		{name: "unknown", profile: resources.ProfileConfigured, dropCache: false},
		{name: "below-supported-core-size", memoryMiB: 127, profile: resources.ProfileCompact, dropCache: true},
		{name: "compact-lower-bound", memoryMiB: 128, profile: resources.ProfileCompact, dropCache: true},
		{name: "compact-upper-bound", memoryMiB: 255, profile: resources.ProfileCompact, dropCache: true},
		{name: "balanced-lower-bound", memoryMiB: 256, profile: resources.ProfileBalanced, dropCache: true},
		{name: "balanced-upper-bound", memoryMiB: 511, profile: resources.ProfileBalanced, dropCache: true},
		{name: "standard-lower-bound", memoryMiB: 512, profile: resources.ProfileStandard, dropCache: true},
		{name: "standard-upper-bound", memoryMiB: 1023, profile: resources.ProfileStandard, dropCache: true},
		{name: "large-lower-bound", memoryMiB: 1024, profile: resources.ProfileLarge, dropCache: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got := resources.Resolve(resources.Limits{
				MemoryBytes: test.memoryMiB << 20,
				CPUs:        4,
			}, resources.Inputs{
				Mode:             resources.ModeAuto,
				InflightBytes:    96 << 20,
				MaxSegmentBytes:  32 << 20,
				StartSegments:    3,
				PrefetchSegments: 3,
			})
			if got.Profile != test.profile || got.DropFileCache != test.dropCache {
				t.Fatalf("profile = %q dropCache = %v, want %q / %v", got.Profile, got.DropFileCache, test.profile, test.dropCache)
			}
		})
	}
}
