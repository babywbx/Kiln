package subtitle

import (
	"slices"
	"testing"
	"time"
)

func TestClipCuesClipsCrossingCuesToHalfOpenWindow(t *testing.T) {
	t.Parallel()

	cues := []Cue{
		{ID: "before", Start: time.Second, End: 3 * time.Second, Text: "before"},
		{ID: "a", Start: time.Second, End: 5 * time.Second, Text: "A & <B>"},
		{ID: "b", Start: 4 * time.Second, End: 7 * time.Second, Text: "line 1\nline 2"},
		{ID: "after", Start: 6 * time.Second, End: 7 * time.Second, Text: "after"},
	}
	got := ClipCues(cues, 3*time.Second, 6*time.Second)
	want := []Cue{
		{ID: "a", Start: 3 * time.Second, End: 5 * time.Second, Text: "A & <B>"},
		{ID: "b", Start: 4 * time.Second, End: 6 * time.Second, Text: "line 1\nline 2"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ClipCues = %#v, want %#v", got, want)
	}
}

func TestWebVTTSegmentAndMarshal(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		cues       []Cue
		start      time.Duration
		end        time.Duration
		mpegTS     uint64
		wantErr    bool
		wantMPEGTS uint64
		wantBody   string
	}{
		{
			name: "rebases times and escapes cue text",
			cues: []Cue{
				{ID: "a", Start: time.Second, End: 5 * time.Second, Text: "A & <B>"},
				{ID: "b", Start: 4 * time.Second, End: 7 * time.Second, Text: "line 1\nline 2"},
			},
			start:      3 * time.Second,
			end:        6 * time.Second,
			mpegTS:     270000,
			wantMPEGTS: 270000,
			wantBody: "WEBVTT\n" +
				"X-TIMESTAMP-MAP=LOCAL:00:00:00.000,MPEGTS:270000\n\n" +
				"a\n00:00:00.000 --> 00:00:02.000\nA &amp; &lt;B&gt;\n\n" +
				"b\n00:00:01.000 --> 00:00:03.000\nline 1\nline 2\n\n",
		},
		{
			name:    "rejects invalid window",
			start:   5 * time.Second,
			end:     5 * time.Second,
			wantErr: true,
		},
		{
			name:       "wraps MPEGTS to 33 bits",
			start:      0,
			end:        time.Second,
			mpegTS:     (1 << 33) + 90,
			wantMPEGTS: 90,
			wantBody:   "WEBVTT\nX-TIMESTAMP-MAP=LOCAL:00:00:00.000,MPEGTS:90\n\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			segment, err := NewWebVTTSegment(tc.cues, tc.start, tc.end, tc.mpegTS)
			if tc.wantErr {
				if err == nil {
					t.Fatal("NewWebVTTSegment unexpectedly accepted an empty window")
				}
				return
			}
			if err != nil {
				t.Fatalf("NewWebVTTSegment: %v", err)
			}
			if segment.MPEGTS != tc.wantMPEGTS {
				t.Fatalf("segment MPEGTS = %d, want %d", segment.MPEGTS, tc.wantMPEGTS)
			}
			got, err := MarshalWebVTT(segment)
			if err != nil {
				t.Fatalf("MarshalWebVTT: %v", err)
			}
			if string(got) != tc.wantBody {
				t.Fatalf("MarshalWebVTT output:\n%s\nwant:\n%s", got, tc.wantBody)
			}
		})
	}
}
