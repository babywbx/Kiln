package packager

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"

	"github.com/babywbx/kiln/modules/apperr"
	"github.com/babywbx/kiln/modules/packager/cmaf"
)

const (
	StageSourceResolve   = "source_resolve"
	StageManifestFetch   = "manifest_fetch"
	StageManifestParse   = "manifest_parse"
	StageClockSync       = "clock_sync"
	StageKeyResolve      = "key_resolve"
	StageInitFetch       = "init_fetch"
	StageInitParse       = "init_parse"
	StageFirstSegment    = "first_segment"
	StageManifestRefresh = "manifest_refresh"
	StageSegmentFetch    = "segment_fetch"
	StageSegmentDecrypt  = "segment_decrypt"
	StageTrackChange     = "track_change"
	StageTimelineStall   = "timeline_stall"
)

const (
	CategoryAuthRejected      = "auth_rejected"
	CategoryNotFound          = "not_found"
	CategoryRateLimited       = "rate_limited"
	CategoryUpstream5xx       = "upstream_5xx"
	CategoryUpstreamHTTP      = "upstream_http"
	CategorySSRFBlocked       = "ssrf_blocked"
	CategoryNetworkTimeout    = "network_timeout"
	CategoryInvalidMedia      = "invalid_media"
	CategoryKeyMissing        = "key_missing"
	CategoryResolverFailed    = "resolver_failed"
	CategoryTrackIncompatible = "track_incompatible"
	CategoryStalledUpstream   = "stalled_upstream"
	CategoryEngineUnavailable = "engine_unavailable"
	CategoryInternal          = "internal"
)

type StageError struct {
	Stage          string
	Category       string
	UpstreamStatus int
	Err            error
}

func (e *StageError) Error() string {
	if e.Err == nil {
		return fmt.Sprintf("%s (%s)", e.Stage, e.Category)
	}
	return e.Err.Error()
}

func (e *StageError) Unwrap() error { return e.Err }

func WrapStageError(stage string, err error) error {
	if err == nil {
		return nil
	}
	var existing *StageError
	if errors.As(err, &existing) {
		return err
	}
	st, cat, code := ClassifyError(stage, err)
	return &StageError{
		Stage:          st,
		Category:       cat,
		UpstreamStatus: code,
		Err:            err,
	}
}

func ClassifyError(defaultStage string, err error) (string, string, int) {
	if err == nil {
		return "", "", 0
	}
	var se *StageError
	if errors.As(err, &se) {
		stage := se.Stage
		if stage == "" {
			stage = defaultStage
		}
		cat := se.Category
		code := se.UpstreamStatus
		if code == 0 {
			code = apperr.UpstreamStatusOf(err)
		}
		if cat == "" {
			cat = classifyCategory(stage, code, err)
		}
		return stage, cat, code
	}
	stage := defaultStage
	if stage == "" {
		stage = inferStageFromMessage(err.Error())
	}
	code := apperr.UpstreamStatusOf(err)
	cat := classifyCategory(stage, code, err)
	return stage, cat, code
}

func inferStageFromMessage(msg string) string {
	lower := strings.ToLower(msg)
	switch {
	case strings.Contains(lower, "source resolver"):
		return StageSourceResolve
	case strings.Contains(lower, "key resolver") || strings.Contains(lower, "no key for kid") || strings.Contains(lower, "missing decryption key"):
		return StageKeyResolve
	case strings.Contains(lower, "parse mpd"):
		return StageManifestParse
	case strings.Contains(lower, "fetch manifest"):
		return StageManifestFetch
	case strings.Contains(lower, "fetch init"):
		return StageInitFetch
	case strings.Contains(lower, "parse init"):
		return StageInitParse
	case strings.Contains(lower, "fetch segment"):
		return StageSegmentFetch
	case strings.Contains(lower, "decrypt segment"):
		return StageSegmentDecrypt
	case strings.Contains(lower, "no segment published"):
		return StageTimelineStall
	case strings.Contains(lower, "representation") || strings.Contains(lower, "codec changed"):
		return StageTrackChange
	default:
		return StageManifestFetch
	}
}

func classifyCategory(stage string, code int, err error) string {
	if code > 0 {
		switch {
		case code == http.StatusUnauthorized || code == http.StatusForbidden:
			return CategoryAuthRejected
		case code == http.StatusNotFound || code == http.StatusGone:
			return CategoryNotFound
		case code == http.StatusTooManyRequests:
			return CategoryRateLimited
		case code >= 500:
			return CategoryUpstream5xx
		case code >= 400:
			return CategoryUpstreamHTTP
		}
	}
	if u, ok := cmaf.Unsupported(err); ok {
		if u.Reason == cmaf.ReasonMissingKey {
			return CategoryKeyMissing
		}
		return CategoryTrackIncompatible
	}
	var fb *FallbackError
	if errors.As(err, &fb) {
		switch fb.Reason {
		case ReasonMissingKey:
			return CategoryKeyMissing
		default:
			return CategoryTrackIncompatible
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return CategoryNetworkTimeout
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return CategoryNetworkTimeout
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "probe target") || strings.Contains(msg, "not allowed") || strings.Contains(msg, "unpinnable"):
		return CategorySSRFBlocked
	case strings.Contains(msg, "resolver"):
		return CategoryResolverFailed
	case strings.Contains(msg, "no key") || strings.Contains(msg, "decryption key"):
		return CategoryKeyMissing
	case strings.Contains(msg, "ffmpeg compatibility engine"):
		return CategoryEngineUnavailable
	case stage == StageTimelineStall || strings.Contains(msg, "no segment published"):
		return CategoryStalledUpstream
	case stage == StageTrackChange || strings.Contains(msg, "codec changed") || strings.Contains(msg, "representation"):
		return CategoryTrackIncompatible
	case stage == StageManifestParse || stage == StageInitParse || strings.Contains(msg, "parse mpd") || strings.Contains(msg, "parse init"):
		return CategoryInvalidMedia
	case strings.Contains(msg, "timeout") || strings.Contains(msg, "connection refused") || strings.Contains(msg, "eof"):
		return CategoryNetworkTimeout
	}
	if ae, ok := apperr.As(err); ok && ae.Code == apperr.CodeUnavailable {
		return CategoryEngineUnavailable
	}
	return CategoryInternal
}

func ShouldPreventFFmpegFallback(err error) bool {
	if err == nil {
		return false
	}
	var fb *FallbackError
	if errors.As(err, &fb) {
		return !fb.Allowed
	}
	stage, cat, _ := ClassifyError("", err)
	switch cat {
	case CategorySSRFBlocked, CategoryResolverFailed, CategoryKeyMissing:
		return true
	case CategoryAuthRejected, CategoryNotFound:
		return stage == StageSourceResolve || stage == StageManifestFetch
	default:
		return false
	}
}
