package subtitle

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

const (
	defaultFrameRate    = 30
	defaultSubFrameRate = 1
	defaultTickRate     = 1
)

type TimingParameters struct {
	FrameRate    float64
	SubFrameRate uint32
	TickRate     float64
}

func (p TimingParameters) withDefaults() TimingParameters {
	if p.FrameRate == 0 {
		p.FrameRate = defaultFrameRate
	}
	if p.SubFrameRate == 0 {
		p.SubFrameRate = defaultSubFrameRate
	}
	if p.TickRate == 0 {
		p.TickRate = defaultTickRate
	}
	return p
}

func ParseTimeExpression(expression string, timing TimingParameters) (time.Duration, error) {
	expression = strings.TrimSpace(expression)
	if expression == "" {
		return 0, fmt.Errorf("empty TTML time expression")
	}
	timing = timing.withDefaults()
	if timing.FrameRate <= 0 || math.IsNaN(timing.FrameRate) || math.IsInf(timing.FrameRate, 0) {
		return 0, fmt.Errorf("invalid frame rate %v", timing.FrameRate)
	}
	if timing.TickRate <= 0 || math.IsNaN(timing.TickRate) || math.IsInf(timing.TickRate, 0) {
		return 0, fmt.Errorf("invalid tick rate %v", timing.TickRate)
	}

	if colon := strings.IndexByte(expression, ':'); colon >= 0 {
		return parseClockTime(expression, colon, timing)
	}
	return parseOffsetTime(expression, timing)
}

func parseOffsetTime(expression string, timing TimingParameters) (time.Duration, error) {
	var numStr, unit string
	if strings.HasSuffix(expression, "ms") {
		numStr = expression[:len(expression)-2]
		unit = "ms"
	} else {
		switch expression[len(expression)-1] {
		case 'h', 'm', 's', 'f', 't':
			numStr = expression[:len(expression)-1]
			unit = expression[len(expression)-1:]
		default:
			return 0, fmt.Errorf("invalid TTML time expression %q", expression)
		}
	}
	if !isUnsignedDecimal(numStr) {
		return 0, fmt.Errorf("invalid TTML time expression %q", expression)
	}
	value, err := strconv.ParseFloat(numStr, 64)
	if err != nil {
		return 0, fmt.Errorf("parse TTML time expression %q: %w", expression, err)
	}
	var seconds float64
	switch unit {
	case "h":
		seconds = value * 60 * 60
	case "m":
		seconds = value * 60
	case "s":
		seconds = value
	case "ms":
		seconds = value / 1000
	case "f":
		seconds = value / timing.FrameRate
	case "t":
		seconds = value / timing.TickRate
	}
	return secondsToDuration(expression, seconds)
}

func parseClockTime(expression string, colon int, timing TimingParameters) (time.Duration, error) {
	hoursStr := expression[:colon]
	rest := expression[colon+1:]
	if len(hoursStr) < 2 || !allDigits(hoursStr) || len(rest) < 5 || rest[2] != ':' {
		return 0, fmt.Errorf("invalid TTML time expression %q", expression)
	}
	minutesStr := rest[:2]
	secondsStr := rest[3:5]
	if !allDigits(minutesStr) || !allDigits(secondsStr) {
		return 0, fmt.Errorf("invalid TTML time expression %q", expression)
	}
	tail := rest[5:]
	var fraction, frames, subframes string
	if tail != "" {
		switch tail[0] {
		case '.':
			fraction = tail[1:]
			if fraction == "" || !allDigits(fraction) {
				return 0, fmt.Errorf("invalid TTML time expression %q", expression)
			}
		case ':':
			if len(tail) < 3 || !allDigits(tail[1:3]) {
				return 0, fmt.Errorf("invalid TTML time expression %q", expression)
			}
			frames = tail[1:3]
			subTail := tail[3:]
			if subTail != "" {
				if subTail[0] != '.' || len(subTail) < 2 || !allDigits(subTail[1:]) {
					return 0, fmt.Errorf("invalid TTML time expression %q", expression)
				}
				subframes = subTail[1:]
			}
		default:
			return 0, fmt.Errorf("invalid TTML time expression %q", expression)
		}
	}

	hours, err := strconv.ParseUint(hoursStr, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid TTML clock hours in %q", expression)
	}
	minutes := uint64(minutesStr[0]-'0')*10 + uint64(minutesStr[1]-'0')
	seconds := uint64(secondsStr[0]-'0')*10 + uint64(secondsStr[1]-'0')
	if minutes >= 60 || seconds >= 60 {
		return 0, fmt.Errorf("invalid TTML clock time %q", expression)
	}

	total := float64(hours)*60*60 + float64(minutes)*60 + float64(seconds)
	if fraction != "" {
		value, err := parseFraction(fraction)
		if err != nil {
			return 0, fmt.Errorf("invalid TTML clock fraction in %q", expression)
		}
		total += value
	}
	if frames != "" {
		frame := uint64(frames[0]-'0')*10 + uint64(frames[1]-'0')
		frameValue := float64(frame)
		if subframes != "" {
			subframe, err := strconv.ParseUint(subframes, 10, 32)
			if err != nil {
				return 0, fmt.Errorf("invalid TTML clock subframe in %q", expression)
			}
			if subframe >= uint64(timing.SubFrameRate) {
				return 0, fmt.Errorf("invalid TTML subframe in %q", expression)
			}
			frameValue += float64(subframe) / float64(timing.SubFrameRate)
		}
		if frameValue >= timing.FrameRate {
			return 0, fmt.Errorf("invalid TTML frame in %q", expression)
		}
		total += frameValue / timing.FrameRate
	}
	return secondsToDuration(expression, total)
}

func parseFraction(digits string) (float64, error) {
	var buf [64]byte
	if 2+len(digits) <= len(buf) {
		buf[0] = '0'
		buf[1] = '.'
		copy(buf[2:], digits)
		return strconv.ParseFloat(string(buf[:2+len(digits)]), 64)
	}
	return strconv.ParseFloat("0."+digits, 64)
}

func isUnsignedDecimal(s string) bool {
	if s == "" {
		return false
	}
	dot := strings.IndexByte(s, '.')
	if dot < 0 {
		return allDigits(s)
	}
	return dot > 0 && dot+1 < len(s) && allDigits(s[:dot]) && allDigits(s[dot+1:])
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return len(s) > 0
}

func secondsToDuration(expression string, seconds float64) (time.Duration, error) {
	nanoseconds := seconds * float64(time.Second)
	if math.IsNaN(nanoseconds) || math.IsInf(nanoseconds, 0) || nanoseconds > math.MaxInt64 || nanoseconds < math.MinInt64 {
		return 0, fmt.Errorf("TTML time expression %q overflows duration", expression)
	}
	return time.Duration(math.Round(nanoseconds)), nil
}
