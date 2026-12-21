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
	if snapshot.Resolver != nil {
		writeResolverMetrics(buf, *snapshot.Resolver)
	}
	if len(snapshot.Failures) > 0 {
		sort.Slice(snapshot.Failures, func(i, j int) bool {
			if snapshot.Failures[i].Stage != snapshot.Failures[j].Stage {
				return snapshot.Failures[i].Stage < snapshot.Failures[j].Stage
			}
			return snapshot.Failures[i].Category < snapshot.Failures[j].Category
		})
		buf.WriteString("# TYPE kiln_session_failures_total counter\n")
		for _, f := range snapshot.Failures {
			buf.WriteString("kiln_session_failures_total{stage=")
			writePromLabel(buf, f.Stage)
			buf.WriteString(",category=")
			writePromLabel(buf, f.Category)
			buf.WriteString("} ")
			appendUint(buf, f.Count)
			buf.WriteByte('\n')
		}
	}
	_, err := w.Write(buf.Bytes())
	return err
}

func writeResolverMetrics(buf *bytes.Buffer, st ResolverStat) {
	buf.WriteString("# TYPE kiln_resolver_requests_total counter\n")
	rows := [...]struct {
		stage   string
		outcome string
		val     uint64
	}{
		{"source", "request", st.SourceRequests},
		{"source", "cache_hit", st.SourceCacheHits},
		{"source", "error", st.SourceErrors},
		{"key", "request", st.KeyRequests},
		{"key", "cache_hit", st.KeyCacheHits},
		{"key", "error", st.KeyErrors},
	}
	for _, r := range rows {
		buf.WriteString("kiln_resolver_requests_total{stage=")
		writePromLabel(buf, r.stage)
		buf.WriteString(",outcome=")
		writePromLabel(buf, r.outcome)
		buf.WriteString("} ")
		appendUint(buf, r.val)
		buf.WriteByte('\n')
	}
	buf.WriteString("# TYPE kiln_resolver_dynamic_keys gauge\nkiln_resolver_dynamic_keys ")
	b := strconv.AppendInt(buf.AvailableBuffer(), int64(st.DynamicKeysTotal), 10)
	buf.Write(b)
	buf.WriteByte('\n')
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
		{"auth_refreshes", stat.AuthRefreshes},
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
	writePackagerIntGauge(buf, channel, "first_playable_ms", stat.FirstPlayableMS)
	writePackagerIntGauge(buf, channel, "manifest_fetch_ms", stat.ManifestFetchMS)
	writePackagerIntGauge(buf, channel, "key_resolve_ms", stat.KeyResolveMS)
	writePackagerIntGauge(buf, channel, "dynamic_keys", int64(stat.DynamicKeys))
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
