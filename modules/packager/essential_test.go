package packager

import (
	"slices"
	"testing"

	"github.com/babywbx/kiln/modules/packager/mpd"
)

func essentialPresentation(videoEssential, audioEssential []string) *mpd.Presentation {
	addressing := mpd.Addressing{
		Mode:      mpd.AddressingTemplateTimeline,
		InitURL:   "https://origin.example.com/live/$RepresentationID$/init.mp4",
		Media:     "https://origin.example.com/live/$RepresentationID$/$Number$.m4s",
		Timescale: 90000,
	}
	return &mpd.Presentation{
		Dynamic: true,
		Periods: []mpd.Period{{
			Representations: []mpd.Representation{
				{
					ID: "tiled", Group: "1", Type: mpd.TypeVideo, Codecs: "avc1.640028",
					Bandwidth: 6000000, Width: 3840, Height: 2160,
					Essential: videoEssential, Addressing: addressing,
				},
				{
					ID: "plain", Group: "2", Type: mpd.TypeVideo, Codecs: "avc1.640028",
					Bandwidth: 3000000, Width: 1920, Height: 1080,
					Addressing: addressing,
				},
				{
					ID: "a0", Group: "3", Type: mpd.TypeAudio, Codecs: "mp4a.40.2",
					Bandwidth: 128000, Lang: "zho",
					Essential: audioEssential, Addressing: addressing,
				},
			},
		}},
	}
}

func TestEssentialProperties(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		videoEssential []string
		audioEssential []string
		preferHeight   int
		wantNative     bool
		wantReason     string
		wantVideoID    string
		wantUnknown    string
	}{
		{
			name:           "spatial tiled video is not selected",
			videoEssential: []string{"urn:mpeg:dash:srd:2014"},
			wantNative:     true,
			wantVideoID:    "plain",
		},
		{
			name:           "spatial tiled audio is not selected",
			audioEssential: []string{"urn:mpeg:dash:srd:2014"},
			wantNative:     false,
			wantReason:     ReasonNoAudio,
		},
		{
			name: "HDR colour properties do not warn",
			videoEssential: []string{
				"urn:mpeg:mpegb:cicp:transfercharacteristics",
				"urn:mpeg:mpegb:cicp:matrixcoefficients",
			},
			preferHeight: 2160,
			wantNative:   true,
			wantVideoID:  "tiled",
		},
		{
			name:           "unrecognized essential property is reported",
			videoEssential: []string{"urn:example:unheard-of:2030"},
			preferHeight:   2160,
			wantNative:     true,
			wantVideoID:    "tiled",
			wantUnknown:    "urn:example:unheard-of:2030",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			plan, err := PlanFromManifest(essentialPresentation(tc.videoEssential, tc.audioEssential), tc.preferHeight)
			if err != nil {
				t.Fatalf("PlanFromManifest: %v", err)
			}
			if plan.Native() != tc.wantNative {
				t.Fatalf("native = %t (engine=%s reason=%s), want %t", plan.Native(), plan.Engine, plan.Reason, tc.wantNative)
			}
			if tc.wantReason != "" && plan.Reason != tc.wantReason {
				t.Errorf("reason = %s, want %s", plan.Reason, tc.wantReason)
			}
			if tc.wantVideoID != "" && plan.Video.ID != tc.wantVideoID {
				t.Fatalf("video = %s, want %s", plan.Video.ID, tc.wantVideoID)
			}
			if tc.wantUnknown == "" {
				if len(plan.UnknownEssential) != 0 {
					t.Errorf("unknown essential = %v, want none", plan.UnknownEssential)
				}
			} else if !slices.Contains(plan.UnknownEssential, tc.wantUnknown) {
				t.Errorf("unknown essential = %v, want %q", plan.UnknownEssential, tc.wantUnknown)
			}
		})
	}
}
