package observe

import (
	"bytes"
	"io"
	"sort"
	"strconv"
	"sync"
)

var metricsBufPool = sync.Pool{
	New: func() any {
		b := &bytes.Buffer{}
		b.Grow(2048)
		return b
	},
}

func (s *Service) WritePrometheus(w io.Writer) error {
	snapshot := s.Snapshot()
	buf := metricsBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer func() {
		if buf.Cap() <= 64<<10 {
			metricsBufPool.Put(buf)
		}
	}()

	buf.WriteString("# TYPE kiln_uptime_seconds gauge\nkiln_uptime_seconds ")
	appendUint(buf, snapshot.UptimeSec)
	buf.WriteByte('\n')

	metrics := [...]struct {
		name  string
		kind  string
		value uint64
	}{
		{"kiln_bytes_in_total", "counter", snapshot.BytesIn},
		{"kiln_bytes_out_total", "counter", snapshot.BytesOut},
		{"kiln_http_requests_total", "counter", snapshot.Requests},
		{"kiln_errors_total", "counter", snapshot.Errors},
		{"kiln_goroutines", "gauge", uint64(snapshot.Goroutines)},
		{"kiln_sessions", "gauge", uint64(snapshot.SessionCount)},
	}
	for _, metric := range metrics {
		buf.WriteString("# TYPE ")
		buf.WriteString(metric.name)
		buf.WriteByte(' ')
		buf.WriteString(metric.kind)
		buf.WriteByte('\n')
		buf.WriteString(metric.name)
		buf.WriteByte(' ')
		appendUint(buf, metric.value)
		buf.WriteByte('\n')
	}
	sort.Slice(snapshot.Sessions, func(i, j int) bool { return snapshot.Sessions[i].ChannelID < snapshot.Sessions[j].ChannelID })
	for _, session := range snapshot.Sessions {
		buf.WriteString("kiln_session_info{channel=")
		writePromLabel(buf, session.ChannelID)
		buf.WriteString(",engine=")
		writePromLabel(buf, session.Engine)
		buf.WriteString(",state=")
		writePromLabel(buf, session.State)
		buf.WriteString("} 1\n")
		if session.Packager == nil {
			continue
		}
		writePackagerMetrics(buf, session.ChannelID, *session.Packager)
	}
	_, err := w.Write(buf.Bytes())
	return err
}

func writePackagerMetrics(buf *bytes.Buffer, channel string, stat PackagerStat) {
	counters := [...]struct {
		name  string
		value uint64
	}{
		{"segments_published", stat.SegmentsPublished},
		{"parts_published", stat.PartsPublished},
		{"segments_fetched", stat.SegmentsFetched},
		{"segment_fetch_errors", stat.SegmentFetchErrs},
		{"manifest_refreshes", stat.ManifestRefreshes},
		{"manifest_errors", stat.ManifestErrs},
		{"discontinuities", stat.Discontinuities},
		{"reanchors", stat.Reanchors},
		{"reresolves", stat.Reresolves},
		{"track_holds", stat.TrackHolds},
		{"key_mismatches", stat.KeyMismatches},
	}
	for _, metric := range counters {
		buf.WriteString("kiln_packager_")
		buf.WriteString(metric.name)
		buf.WriteString("_total{channel=")
		writePromLabel(buf, channel)
		buf.WriteString("} ")
		appendUint(buf, metric.value)
		buf.WriteByte('\n')
	}

	writePackagerFloatGauge(buf, channel, "decrypt_seconds", stat.DecryptSeconds)
	writePackagerIntGauge(buf, channel, "cache_bytes", stat.CacheBytes)
	writePackagerIntGauge(buf, channel, "cache_items", int64(stat.CacheItems))
	writePackagerUintGauge(buf, channel, "video_frontier", stat.VideoFrontier)
	writePackagerUintGauge(buf, channel, "audio_frontier", stat.AudioFrontier)
	writePackagerIntGauge(buf, channel, "video_tracks", int64(stat.VideoTracks))
	writePackagerIntGauge(buf, channel, "audio_tracks", int64(stat.AudioTracks))
	writePackagerIntGauge(buf, channel, "text_tracks", int64(stat.TextTracks))
	writePackagerFloatGauge(buf, channel, "clock_offset_seconds", stat.ClockOffsetSeconds)
}

func writePackagerGaugePrefix(buf *bytes.Buffer, channel, name string) {
	buf.WriteString("kiln_packager_")
	buf.WriteString(name)
	buf.WriteString("{channel=")
	writePromLabel(buf, channel)
	buf.WriteString("} ")
}

func writePackagerUintGauge(buf *bytes.Buffer, channel, name string, val uint64) {
	writePackagerGaugePrefix(buf, channel, name)
	appendUint(buf, val)
	buf.WriteByte('\n')
}

func writePackagerIntGauge(buf *bytes.Buffer, channel, name string, val int64) {
	writePackagerGaugePrefix(buf, channel, name)
	b := strconv.AppendInt(buf.AvailableBuffer(), val, 10)
	buf.Write(b)
	buf.WriteByte('\n')
}

func writePackagerFloatGauge(buf *bytes.Buffer, channel, name string, val float64) {
	writePackagerGaugePrefix(buf, channel, name)
	b := strconv.AppendFloat(buf.AvailableBuffer(), val, 'f', -1, 64)
	buf.Write(b)
	buf.WriteByte('\n')
}

func appendUint(buf *bytes.Buffer, val uint64) {
	b := strconv.AppendUint(buf.AvailableBuffer(), val, 10)
	buf.Write(b)
}

func writePromLabel(buf *bytes.Buffer, value string) {
	buf.WriteByte('"')
	for i := 0; i < len(value); i++ {
		switch value[i] {
		case '\\':
			buf.WriteString(`\\`)
		case '\n':
			buf.WriteString(`\n`)
		case '"':
			buf.WriteString(`\"`)
		default:
			buf.WriteByte(value[i])
		}
	}
	buf.WriteByte('"')
}
