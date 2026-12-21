package mpd

import (
	"testing"
	"time"
)

func BenchmarkTimelineSteadyStateAfter(b *testing.B) {
	ast := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now := ast.Add(2 * time.Hour)
	rep := Representation{
		ID:        "video-1080p",
		Bandwidth: 6000000,
		Addressing: Addressing{
			Mode:        AddressingTemplateTimeline,
			Timescale:   1000,
			StartNumber: 1,
			Media:       "https://cdn.example.com/live/$RepresentationID$/seg-$Number$-$Time$.m4s",
			Timeline: []TimelineEntry{
				{Time: 0, Duration: 2000, Repeat: 3599},
			},
		},
	}
	pres := &Presentation{
		Dynamic:               true,
		AvailabilityStartTime: ast,
		TimeShiftBufferDepth:  2 * time.Hour,
		Periods:               []Period{{Representations: []Representation{rep}}},
	}
	full, err := pres.AvailableSegments(0, rep, now)
	if err != nil || len(full) != 3600 {
		b.Fatalf("expected 3600 DVR segments, got %d (%v)", len(full), err)
	}
	lastPublishedTime := full[len(full)-2].Time

	b.Run("FullWindow3600", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			segs, sErr := pres.AvailableSegments(0, rep, now)
			if sErr != nil || len(segs) != 3600 {
				b.Fatalf("unexpected: %d %v", len(segs), sErr)
			}
		}
	})

	b.Run("AfterLastTime3600", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			segs, _, hasAny, sErr := pres.AvailableSegmentsAfter(0, rep, now, lastPublishedTime)
			if sErr != nil || !hasAny || len(segs) != 1 {
				b.Fatalf("unexpected: %d %v %v", len(segs), hasAny, sErr)
			}
		}
	})
}
