package hls

import (
	"bytes"
	"strconv"
)

const MasterName = "master.m3u8"

const programDateLayout = "2006-01-02T15:04:05.000Z07:00"

func mediaPlaylist(t *track, endList bool) []byte {
	return mediaPlaylistWithOptions(t, endList, PlaylistOptions{})
}

func mediaPlaylistWithOptions(t *track, endList bool, options PlaylistOptions) []byte {
	b := make([]byte, 0, 128+len(t.segments)*96)
	lowLatency := t.hasParts()
	skipped := 0
	if lowLatency && !endList && options.Skip {
		skipped = deltaSkipCount(t)
	}
	b = appendMediaHeader(b, t, lowLatency || skipped > 0, endList)
	if skipped > 0 {
		b = append(b, "#EXT-X-SKIP:SKIPPED-SEGMENTS="...)
		b = strconv.AppendInt(b, int64(skipped), 10)
		b = append(b, '\n')
	}
	currentMap := ""
	for i := skipped; i < len(t.segments); i++ {
		b = appendMediaSegment(b, t.segments[i], i == skipped, &currentMap)
	}
	if lowLatency {
		if t.initName != "" && t.initName != currentMap {
			b = appendQuotedLine(b, "#EXT-X-MAP:URI=", t.initName)
		}
		for _, part := range t.parts {
			b = appendPart(b, part)
		}
		if !endList && t.hasHint {
			b = appendQuotedLine(b, "#EXT-X-PRELOAD-HINT:TYPE=PART,URI=", t.hint.Name)
		}
	}
	if endList {
		b = append(b, "#EXT-X-ENDLIST\n"...)
	}
	return b
}

func appendMediaHeader(dst []byte, t *track, lowLatency, endList bool) []byte {
	target := t.target
	if target == 0 {
		target = 1
	}
	version := 7
	if lowLatency {
		version = 9
	}
	dst = append(dst, "#EXTM3U\n#EXT-X-VERSION:"...)
	dst = strconv.AppendInt(dst, int64(version), 10)
	dst = append(dst, "\n#EXT-X-TARGETDURATION:"...)
	dst = strconv.AppendInt(dst, int64(target), 10)
	dst = append(dst, "\n#EXT-X-MEDIA-SEQUENCE:"...)
	dst = strconv.AppendUint(dst, t.mediaSequence, 10)
	dst = append(dst, "\n#EXT-X-DISCONTINUITY-SEQUENCE:"...)
	dst = strconv.AppendUint(dst, t.discontinuitySequence, 10)
	dst = append(dst, '\n')
	if lowLatency {
		partTarget := t.partTarget
		if partTarget <= 0 {
			partTarget = 0.5
		}
		if !endList {
			dst = append(dst, "#EXT-X-SERVER-CONTROL:CAN-BLOCK-RELOAD=YES,CAN-SKIP-UNTIL="...)
			dst = strconv.AppendFloat(dst, float64(target)*6, 'f', 6, 64)
			dst = append(dst, ",PART-HOLD-BACK="...)
			dst = strconv.AppendFloat(dst, partTarget*2, 'f', 6, 64)
			dst = append(dst, '\n')
		}
		dst = append(dst, "#EXT-X-PART-INF:PART-TARGET="...)
		dst = strconv.AppendFloat(dst, partTarget, 'f', 6, 64)
		dst = append(dst, '\n')
	}
	return dst
}

func appendMediaSegment(dst []byte, s segment, first bool, currentMap *string) []byte {
	dst = appendMediaSegmentPrefix(dst, s, first, currentMap)
	for _, part := range s.Parts {
		dst = appendPart(dst, part)
	}
	dst = append(dst, "#EXTINF:"...)
	dst = strconv.AppendFloat(dst, s.Duration, 'f', 6, 64)
	dst = append(dst, ",\n"...)
	dst = append(dst, s.Name...)
	return append(dst, '\n')
}

func appendMediaSegmentPrefix(dst []byte, s segment, first bool, currentMap *string) []byte {
	if s.Discontinuity {
		dst = append(dst, "#EXT-X-DISCONTINUITY\n"...)
	}
	if s.InitName != "" && s.InitName != *currentMap {
		dst = appendQuotedLine(dst, "#EXT-X-MAP:URI=", s.InitName)
		*currentMap = s.InitName
	}
	if !s.At.IsZero() && (first || s.Discontinuity) {
		dst = append(dst, "#EXT-X-PROGRAM-DATE-TIME:"...)
		dst = s.At.AppendFormat(dst, programDateLayout)
		dst = append(dst, '\n')
	}
	for _, dateRange := range s.DateRanges {
		start := len(dst)
		dst = dateRange.AppendTag(dst)
		if !bytes.HasPrefix(dst[start:], []byte("#EXT-X-DATERANGE:")) || bytes.ContainsAny(dst[start:], "\r\n") {
			dst = dst[:start]
			continue
		}
		dst = append(dst, '\n')
	}
	return dst
}

func appendPart(dst []byte, part partialSegment) []byte {
	dst = append(dst, "#EXT-X-PART:DURATION="...)
	dst = strconv.AppendFloat(dst, part.Duration, 'f', 6, 64)
	dst = append(dst, ",URI="...)
	dst = strconv.AppendQuote(dst, part.Name)
	if part.Independent {
		dst = append(dst, ",INDEPENDENT=YES"...)
	}
	return append(dst, '\n')
}

func appendQuotedLine(dst []byte, prefix, value string) []byte {
	dst = append(dst, prefix...)
	dst = strconv.AppendQuote(dst, value)
	return append(dst, '\n')
}

func deltaSkipCount(t *track) int {
	if len(t.segments) < 2 {
		return 0
	}
	boundary := float64(max(t.target, 1) * 6)
	total := 0.0
	for _, s := range t.segments {
		total += s.Duration
	}
	skipped := 0
	remaining := total
	for _, s := range t.segments {
		remaining -= s.Duration
		if remaining < boundary {
			break
		}
		skipped++
	}
	return skipped
}

func masterPlaylist(tracks []*track, independent bool) []byte {
	var videoBuf, audioBuf, subtitleBuf [16]*track
	videos := videoBuf[:0]
	audios := audioBuf[:0]
	subtitles := subtitleBuf[:0]
	for _, t := range tracks {
		switch t.Kind {
		case KindVideo:
			videos = append(videos, t)
		case KindAudio:
			audios = append(audios, t)
		case KindSubtitle:
			subtitles = append(subtitles, t)
		}
	}

	b := make([]byte, 0, 128+len(tracks)*160)
	b = append(b, "#EXTM3U\n#EXT-X-VERSION:7\n"...)
	if independent {
		b = append(b, "#EXT-X-INDEPENDENT-SEGMENTS\n"...)
	}

	hasDefault := false
	for _, audio := range audios {
		if audio.Default {
			hasDefault = true
			break
		}
	}
	defaultWritten := false
	for i, a := range audios {
		lang := a.Lang
		if lang == "" {
			lang = "und"
		}
		label := a.Label
		if label == "" {
			label = a.Name
		}
		isDefault := (!hasDefault && i == 0) || (a.Default && !defaultWritten)
		defaultWritten = defaultWritten || isDefault
		b = append(b, `#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME=`...)
		b = strconv.AppendQuote(b, label)
		b = append(b, ",LANGUAGE="...)
		b = strconv.AppendQuote(b, lang)
		b = append(b, ",DEFAULT="...)
		b = append(b, yesNo(isDefault)...)
		b = append(b, `,AUTOSELECT=YES,CHANNELS="`...)
		b = strconv.AppendInt(b, int64(max(a.Channels, 2)), 10)
		b = append(b, `",URI=`...)
		b = appendQuotedPlaylistURI(b, a.Name)
		b = append(b, '\n')
	}

	subtitleDefaultWritten := false
	for _, subtitle := range subtitles {
		lang := subtitle.Lang
		if lang == "" {
			lang = "und"
		}
		label := subtitle.Label
		if label == "" {
			label = subtitle.Name
		}
		isDefault := subtitle.Default && !subtitleDefaultWritten && !subtitle.Forced
		subtitleDefaultWritten = subtitleDefaultWritten || isDefault
		b = append(b, `#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="subtitles",NAME=`...)
		b = strconv.AppendQuote(b, label)
		b = append(b, ",LANGUAGE="...)
		b = strconv.AppendQuote(b, lang)
		b = append(b, ",DEFAULT="...)
		b = append(b, yesNo(isDefault)...)
		b = append(b, ",AUTOSELECT=YES,FORCED="...)
		b = append(b, yesNo(subtitle.Forced)...)
		b = append(b, ",URI="...)
		b = appendQuotedPlaylistURI(b, subtitle.Name)
		b = append(b, '\n')
	}

	if len(videos) == 0 {
		for _, a := range audios {
			b = append(b, "#EXT-X-STREAM-INF:BANDWIDTH="...)
			b = strconv.AppendInt(b, int64(max(a.Bandwidth, 1)), 10)
			b = append(b, ",CODECS="...)
			b = strconv.AppendQuote(b, a.Codec)
			b = append(b, '\n')
			b = append(b, a.Name...)
			b = append(b, ".m3u8\n"...)
		}
		return b
	}

	for _, video := range videos {
		bandwidth := video.Bandwidth
		if len(audios) > 0 {
			bandwidth += audios[0].Bandwidth
		}
		b = append(b, "#EXT-X-STREAM-INF:BANDWIDTH="...)
		b = strconv.AppendInt(b, int64(max(bandwidth, 1)), 10)
		b = append(b, ",CODECS="...)
		if len(audios) > 0 {
			b = appendQuotedPair(b, video.Codec, audios[0].Codec)
		} else {
			b = strconv.AppendQuote(b, video.Codec)
		}
		if video.Width > 0 && video.Height > 0 {
			b = append(b, ",RESOLUTION="...)
			b = strconv.AppendInt(b, int64(video.Width), 10)
			b = append(b, 'x')
			b = strconv.AppendInt(b, int64(video.Height), 10)
		}
		if video.FrameRate > 0 {
			b = append(b, ",FRAME-RATE="...)
			b = strconv.AppendFloat(b, video.FrameRate, 'f', 3, 64)
		}
		if len(audios) > 0 {
			b = append(b, `,AUDIO="audio"`...)
		}
		if len(subtitles) > 0 {
			b = append(b, `,SUBTITLES="subtitles"`...)
		}
		b = append(b, '\n')
		b = append(b, video.Name...)
		b = append(b, ".m3u8\n"...)
	}
	return b
}

func appendQuotedPlaylistURI(dst []byte, name string) []byte {
	var buf [96]byte
	if len(name)+5 <= len(buf) {
		n := copy(buf[:], name)
		copy(buf[n:], ".m3u8")
		return strconv.AppendQuote(dst, string(buf[:n+5]))
	}
	return strconv.AppendQuote(dst, name+".m3u8")
}

func appendQuotedPair(dst []byte, first, second string) []byte {
	var buf [96]byte
	if len(first)+1+len(second) <= len(buf) {
		n := copy(buf[:], first)
		buf[n] = ','
		copy(buf[n+1:], second)
		return strconv.AppendQuote(dst, string(buf[:n+1+len(second)]))
	}
	return strconv.AppendQuote(dst, first+","+second)
}

func yesNo(v bool) string {
	if v {
		return "YES"
	}
	return "NO"
}
