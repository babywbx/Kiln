package mpd

import (
	"fmt"
	"strconv"
	"strings"
)

func expandStatic(tmpl, repID string, bandwidth int) string {
	return expandTemplate(tmpl, repID, bandwidth, 0, 0, false)
}

func expandIdentifiers(tmpl, repID string, bandwidth int, number, time uint64) string {
	return expandTemplate(tmpl, repID, bandwidth, number, time, true)
}

func expandTemplate(tmpl, repID string, bandwidth int, number, time uint64, allowDynamic bool) string {
	first := strings.IndexByte(tmpl, '$')
	if first < 0 {
		return tmpl
	}
	var b strings.Builder
	b.Grow(max(len(tmpl), 24))
	b.WriteString(tmpl[:first])

	for i := first; i < len(tmpl); {
		end := strings.IndexByte(tmpl[i+1:], '$')
		if end < 0 {
			b.WriteString(tmpl[i:])
			break
		}
		body := tmpl[i+1 : i+1+end]
		i += end + 2
		if body == "" {
			b.WriteByte('$')
		} else {
			name, format, _ := strings.Cut(body, "%")
			switch {
			case name == "RepresentationID":
				b.WriteString(repID)
			case name == "Bandwidth":
				writeFormattedUint(&b, uint64(bandwidth), format)
			case allowDynamic && name == "Number":
				writeFormattedUint(&b, number, format)
			case allowDynamic && name == "Time":
				writeFormattedUint(&b, time, format)
			default:
				b.WriteByte('$')
				b.WriteString(body)
				b.WriteByte('$')
			}
		}

		if i >= len(tmpl) {
			break
		}
		next := strings.IndexByte(tmpl[i:], '$')
		if next < 0 {
			b.WriteString(tmpl[i:])
			break
		}
		if next > 0 {
			b.WriteString(tmpl[i : i+next])
			i += next
		}
	}
	return b.String()
}

func writeFormattedUint(b *strings.Builder, v uint64, format string) {
	var digits [64]byte
	if format == "" || !strings.HasSuffix(format, "d") {
		b.Write(strconv.AppendUint(digits[:0], v, 10))
		return
	}
	spec := format[:len(format)-1]
	if spec == "" {
		b.Write(strconv.AppendUint(digits[:0], v, 10))
		return
	}
	width := 0
	for i := 0; i < len(spec); i++ {
		c := spec[i]
		if c < '0' || c > '9' || width > 44 {
			b.Write(fmt.Appendf(digits[:0], "%"+format, v))
			return
		}
		width = width*10 + int(c-'0')
	}
	if width > 44 {
		b.Write(fmt.Appendf(digits[:0], "%"+format, v))
		return
	}
	num := strconv.AppendUint(digits[44:44], v, 10)
	if pad := width - len(num); pad > 0 {
		padChar := byte(' ')
		if spec[0] == '0' {
			padChar = '0'
		}
		for idx := range pad {
			digits[idx] = padChar
		}
		b.Write(digits[:pad])
	}
	b.Write(num)
}
