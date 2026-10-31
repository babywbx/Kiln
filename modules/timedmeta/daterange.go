package timedmeta

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

const (
	dateRangeTimeLayout = "2006-01-02T15:04:05.000Z07:00"
	upperHexDigits      = "0123456789ABCDEF"
)

type DateRange struct {
	ID              string
	Class           string
	StartDate       time.Time
	EndDate         *time.Time
	Duration        *time.Duration
	PlannedDuration *time.Duration
	SCTE35Out       string
	SCTE35In        string
	SCTE35Cmd       string
}

func (d DateRange) Equal(other DateRange) bool {
	return d.ID == other.ID &&
		d.Class == other.Class &&
		d.StartDate.Equal(other.StartDate) &&
		equalTimePointer(d.EndDate, other.EndDate) &&
		equalDurationPointer(d.Duration, other.Duration) &&
		equalDurationPointer(d.PlannedDuration, other.PlannedDuration) &&
		d.SCTE35Out == other.SCTE35Out &&
		d.SCTE35In == other.SCTE35In &&
		d.SCTE35Cmd == other.SCTE35Cmd
}

func equalTimePointer(left, right *time.Time) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return left.Equal(*right)
}

func equalDurationPointer(left, right *time.Duration) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func MergeDateRange(previous, observation DateRange) DateRange {
	if previous.ID == "" || previous.ID != observation.ID {
		return observation
	}
	merged := previous
	if merged.Class == "" {
		merged.Class = observation.Class
	}
	if merged.StartDate.IsZero() {
		merged.StartDate = observation.StartDate
	}
	if observation.SCTE35Out != "" {
		merged.SCTE35Out = observation.SCTE35Out
		merged.StartDate = observation.StartDate
		merged.PlannedDuration = observation.PlannedDuration
	}
	if observation.SCTE35In != "" {
		merged.SCTE35In = observation.SCTE35In
		if !observation.StartDate.IsZero() {
			end := observation.StartDate
			merged.EndDate = &end
			if !merged.StartDate.IsZero() && !end.Before(merged.StartDate) {
				duration := end.Sub(merged.StartDate)
				merged.Duration = &duration
			}
		}
	}
	if observation.SCTE35Cmd != "" {
		merged.SCTE35Cmd = observation.SCTE35Cmd
		if observation.Duration != nil {
			merged.Duration = observation.Duration
		}
	}
	return merged
}

func (e Event) DateRange(anchor ClockAnchor) (DateRange, bool, error) {
	start, err := e.wallClock(anchor)
	if err != nil {
		return DateRange{}, false, err
	}
	if e.Kind != KindSCTE35 || e.SCTE35 == nil {
		return DateRange{}, false, nil
	}

	var idBuf [28]byte
	dr := DateRange{
		ID:        string(strconv.AppendUint(append(idBuf[:0], "scte35-"...), uint64(e.SCTE35.EventID), 10)),
		Class:     "com.apple.hls.scte35",
		StartDate: start,
	}
	command := upperHex0x(e.Payload)
	switch e.SCTE35.Direction {
	case DirectionOut:
		dr.SCTE35Out = command
		if e.SCTE35.BreakDuration90k != nil {
			duration, durationErr := ticksDuration(*e.SCTE35.BreakDuration90k, 90000)
			if durationErr != nil {
				return DateRange{}, false, durationErr
			}
			dr.PlannedDuration = &duration
		}
	case DirectionIn:
		dr.SCTE35In = command
	default:
		dr.SCTE35Cmd = command
		if e.Duration > 0 {
			duration, durationErr := ticksDuration(e.Duration, e.TimeScale)
			if durationErr != nil {
				return DateRange{}, false, durationErr
			}
			dr.Duration = &duration
		}
	}
	return dr, true, nil
}

func (e Event) wallClock(anchor ClockAnchor) (time.Time, error) {
	if e.TimeScale == 0 {
		return time.Time{}, errorsf("event timescale is zero")
	}
	if anchor.TimeScale == 0 {
		return time.Time{}, errorsf("clock anchor timescale is zero")
	}
	if anchor.WallClock.IsZero() {
		return time.Time{}, errorsf("clock anchor wall time is zero")
	}
	eventOffset, err := ticksDuration(e.PresentationTime, e.TimeScale)
	if err != nil {
		return time.Time{}, err
	}
	anchorOffset, err := ticksDuration(anchor.PresentationTime, anchor.TimeScale)
	if err != nil {
		return time.Time{}, err
	}
	return anchor.WallClock.Add(eventOffset - anchorOffset), nil
}

func ticksDuration(ticks uint64, scale uint32) (time.Duration, error) {
	if scale == 0 {
		return 0, errorsf("timescale is zero")
	}
	seconds := ticks / uint64(scale)
	if seconds > uint64(math.MaxInt64/int64(time.Second)) {
		return 0, errorsf("timestamp exceeds time.Duration")
	}
	remainder := ticks % uint64(scale)
	nanos := remainder * uint64(time.Second) / uint64(scale)
	return time.Duration(seconds)*time.Second + time.Duration(nanos), nil
}

func errorsf(message string) error { return fmt.Errorf("timedmeta: %s", message) }

func (d DateRange) AppendTag(dst []byte) []byte {
	dst = append(dst, `#EXT-X-DATERANGE:ID="`...)
	dst = appendEscapedAttribute(dst, d.ID)
	dst = append(dst, `",CLASS="`...)
	dst = appendEscapedAttribute(dst, d.Class)
	dst = append(dst, `",START-DATE="`...)
	dst = d.StartDate.AppendFormat(dst, dateRangeTimeLayout)
	dst = append(dst, '"')
	if d.EndDate != nil {
		dst = append(dst, `,END-DATE="`...)
		dst = d.EndDate.AppendFormat(dst, dateRangeTimeLayout)
		dst = append(dst, '"')
	}
	if d.Duration != nil {
		dst = append(dst, ",DURATION="...)
		dst = strconv.AppendFloat(dst, d.Duration.Seconds(), 'f', 6, 64)
	}
	if d.PlannedDuration != nil {
		dst = append(dst, ",PLANNED-DURATION="...)
		dst = strconv.AppendFloat(dst, d.PlannedDuration.Seconds(), 'f', 6, 64)
	}
	if d.SCTE35Out != "" {
		dst = append(dst, `,SCTE35-OUT="`...)
		dst = appendEscapedAttribute(dst, d.SCTE35Out)
		dst = append(dst, '"')
	}
	if d.SCTE35In != "" {
		dst = append(dst, `,SCTE35-IN="`...)
		dst = appendEscapedAttribute(dst, d.SCTE35In)
		dst = append(dst, '"')
	}
	if d.SCTE35Cmd != "" {
		dst = append(dst, `,SCTE35-CMD="`...)
		dst = appendEscapedAttribute(dst, d.SCTE35Cmd)
		dst = append(dst, '"')
	}
	return dst
}

func (d DateRange) MarshalTag() string {
	var buf [256]byte
	return string(d.AppendTag(buf[:0]))
}

func upperHex0x(payload []byte) string {
	var b strings.Builder
	b.Grow(2 + len(payload)*2)
	b.WriteString("0x")
	for _, v := range payload {
		b.WriteByte(upperHexDigits[v>>4])
		b.WriteByte(upperHexDigits[v&0x0f])
	}
	return b.String()
}

func appendEscapedAttribute(dst []byte, value string) []byte {
	start := 0
	for i := 0; i < len(value); i++ {
		switch value[i] {
		case '\\':
			dst = append(dst, value[start:i]...)
			dst = append(dst, '\\', '\\')
			start = i + 1
		case '"':
			dst = append(dst, value[start:i]...)
			dst = append(dst, '\\', '"')
			start = i + 1
		case '\r', '\n':
			dst = append(dst, value[start:i]...)
			start = i + 1
		}
	}
	return append(dst, value[start:]...)
}
