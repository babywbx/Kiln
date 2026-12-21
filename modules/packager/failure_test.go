package packager

import (
	"errors"
	"testing"

	"github.com/babywbx/kiln/modules/apperr"
)

func TestShouldPreventFFmpegFallback(t *testing.T) {
	t.Parallel()
	notFound := apperr.NewUpstreamStatus(404, "upstream status 404")
	forbidden := apperr.NewUpstreamStatus(403, "upstream status 403")
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"manifest 403", WrapStageError(StageManifestFetch, forbidden), true},
		{"manifest 404", WrapStageError(StageManifestFetch, notFound), true},
		{"source resolver failure", WrapStageError(StageSourceResolve, errors.New("source resolver returned status 500")), true},
		{"first segment 404", WrapStageError(StageFirstSegment, notFound), false},
		{"init 404", WrapStageError(StageInitFetch, notFound), false},
		{"allowed kid mismatch", &FallbackError{Reason: ReasonKIDMismatch, Allowed: true, Err: errors.New("kid mismatch")}, false},
		{"disallowed missing key", &FallbackError{Reason: ReasonMissingKey, Allowed: false, Err: errors.New("no key")}, true},
		{"timeout", WrapStageError(StageManifestFetch, errors.New("read timeout")), false},
	}
	for _, tc := range cases {
		if got := ShouldPreventFFmpegFallback(tc.err); got != tc.want {
			t.Errorf("%s: ShouldPreventFFmpegFallback = %v, want %v", tc.name, got, tc.want)
		}
	}
}
