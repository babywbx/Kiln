package subtitle

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

const mpegTSTimestampMask = (1 << 33) - 1

func ClipCues(cues []Cue, start, end time.Duration) []Cue {
	if end <= start {
		return nil
	}
	clipped := make([]Cue, 0, len(cues))
	for _, cue := range cues {
		if cue.End <= start || cue.Start >= end || cue.End <= cue.Start {
			continue
		}
		if cue.Start < start {
			cue.Start = start
		}
		if cue.End > end {
			cue.End = end
		}
		clipped = append(clipped, cue)
	}
	return clipped
}

func NewWebVTTSegment(cues []Cue, start, end time.Duration, mpegTS uint64) (WebVTTSegment, error) {
	if end <= start {
		return WebVTTSegment{}, fmt.Errorf("invalid WebVTT segment window [%v, %v)", start, end)
	}
	return WebVTTSegment{
		Start:  start,
		End:    end,
		MPEGTS: mpegTS & mpegTSTimestampMask,
		Cues:   ClipCues(cues, start, end),
	}, nil
}

func MarshalWebVTT(segment WebVTTSegment) ([]byte, error) {
	if segment.End <= segment.Start {
		return nil, fmt.Errorf("invalid WebVTT segment window [%v, %v)", segment.Start, segment.End)
	}

	est := 64
	for _, cue := range segment.Cues {
		est += len(cue.ID) + len(cue.Text) + 40
	}
	out := make([]byte, 0, est)
	out = append(out, "WEBVTT\nX-TIMESTAMP-MAP=LOCAL:00:00:00.000,MPEGTS:"...)
	out = strconv.AppendUint(out, segment.MPEGTS, 10)
	out = append(out, '\n', '\n')

	for _, cue := range segment.Cues {
		if cue.End <= segment.Start || cue.Start >= segment.End || cue.End <= cue.Start {
			continue
		}
		start := max(cue.Start, segment.Start)
		end := min(cue.End, segment.End)
		if validCueID(cue.ID) {
			out = append(out, cue.ID...)
			out = append(out, '\n')
		}
		out = appendWebVTTTime(out, start-segment.Start)
		out = append(out, " --> "...)
		out = appendWebVTTTime(out, end-segment.Start)
		out = append(out, '\n')
		out = appendEscapedWebVTTText(out, cue.Text)
		out = append(out, '\n', '\n')
	}
	return out, nil
}

func validCueID(id string) bool {
	return id != "" && !strings.ContainsAny(id, "\r\n") && !strings.Contains(id, "-->")
}

func appendWebVTTTime(dst []byte, value time.Duration) []byte {
	if value < 0 {
		value = 0
	}
	totalMilliseconds := value.Round(time.Millisecond).Milliseconds()
	hours := totalMilliseconds / 3_600_000
	totalMilliseconds %= 3_600_000
	minutes := totalMilliseconds / 60_000
	totalMilliseconds %= 60_000
	seconds := totalMilliseconds / 1_000
	milliseconds := totalMilliseconds % 1_000
	if hours < 100 {
		dst = append(dst, byte('0'+hours/10), byte('0'+hours%10))
	} else {
		dst = strconv.AppendInt(dst, hours, 10)
	}
	return append(
		dst,
		':',
		byte('0'+minutes/10), byte('0'+minutes%10),
		':',
		byte('0'+seconds/10), byte('0'+seconds%10),
		'.',
		byte('0'+milliseconds/100), byte('0'+(milliseconds/10)%10), byte('0'+milliseconds%10),
	)
}

func appendEscapedWebVTTText(dst []byte, s string) []byte {
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\r':
			dst = append(dst, s[start:i]...)
			dst = append(dst, '\n')
			if i+1 < len(s) && s[i+1] == '\n' {
				i++
			}
			start = i + 1
		case '&':
			dst = append(dst, s[start:i]...)
			dst = append(dst, "&amp;"...)
			start = i + 1
		case '<':
			dst = append(dst, s[start:i]...)
			dst = append(dst, "&lt;"...)
			start = i + 1
		case '>':
			dst = append(dst, s[start:i]...)
			dst = append(dst, "&gt;"...)
			start = i + 1
		}
	}
	return append(dst, s[start:]...)
}
