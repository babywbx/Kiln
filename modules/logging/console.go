package logging

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

type consoleHandler struct {
	mu    *sync.Mutex
	w     io.Writer
	opts  slog.HandlerOptions
	attrs []slog.Attr
	group string
	color bool
}

func newConsoleHandler(w io.Writer, opts *slog.HandlerOptions, color bool) *consoleHandler {
	h := &consoleHandler{mu: &sync.Mutex{}, w: w, color: color}
	if opts != nil {
		h.opts = *opts
	}
	if h.opts.Level == nil {
		h.opts.Level = slog.LevelInfo
	}
	return h
}

func (h *consoleHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= h.opts.Level.Level()
}

func (h *consoleHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	cp := *h
	cp.attrs = append(append([]slog.Attr{}, h.attrs...), attrs...)
	return &cp
}

func (h *consoleHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	cp := *h
	if h.group != "" {
		cp.group = h.group + "." + name
	} else {
		cp.group = name
	}
	cp.attrs = append([]slog.Attr{}, h.attrs...)
	return &cp
}

type flatAttr struct {
	key string
	val slog.Value
}

type consoleBuf struct {
	out   []byte
	attrs []flatAttr
}

var consoleBufPool = sync.Pool{
	New: func() any {
		return &consoleBuf{
			out:   make([]byte, 0, 256),
			attrs: make([]flatAttr, 0, 16),
		}
	},
}

func (cb *consoleBuf) addAttr(prefix string, a slog.Attr) {
	a.Value = a.Value.Resolve()
	key := a.Key
	if prefix != "" {
		key = prefix + "." + key
	}
	if a.Value.Kind() == slog.KindGroup {
		for _, ga := range a.Value.Group() {
			cb.addAttr(key, ga)
		}
		return
	}
	if key == "" || key == "service" {
		return
	}
	for i := range cb.attrs {
		if cb.attrs[i].key == key {
			cb.attrs[i].val = a.Value
			return
		}
	}
	cb.attrs = append(cb.attrs, flatAttr{key: key, val: a.Value})
}

func (h *consoleHandler) Handle(_ context.Context, r slog.Record) error {
	cb := consoleBufPool.Get().(*consoleBuf)
	cb.out = cb.out[:0]
	cb.attrs = cb.attrs[:0]
	defer func() {
		if cap(cb.out) <= 16<<10 && cap(cb.attrs) <= 64 {
			clear(cb.attrs[:cap(cb.attrs)])
			consoleBufPool.Put(cb)
		}
	}()

	ts := r.Time
	if ts.IsZero() {
		ts = time.Now()
	}
	cb.out = ts.AppendFormat(cb.out, "2006-01-02 15:04:05")
	cb.out = append(cb.out, "  "...)

	lvl := levelTag(r.Level)
	if h.color {
		cb.out = append(cb.out, levelColor(r.Level)...)
		cb.out = append(cb.out, lvl...)
		cb.out = append(cb.out, ansiReset...)
	} else {
		cb.out = append(cb.out, lvl...)
	}
	cb.out = append(cb.out, "  "...)

	for _, a := range h.attrs {
		cb.addAttr(h.group, a)
	}
	r.Attrs(func(a slog.Attr) bool {
		cb.addAttr(h.group, a)
		return true
	})

	for i := range cb.attrs {
		if cb.attrs[i].key == "channel" {
			ch := valueString(cb.attrs[i].val)
			copy(cb.attrs[i:], cb.attrs[i+1:])
			cb.attrs = cb.attrs[:len(cb.attrs)-1]
			if ch != "" {
				if h.color {
					cb.out = append(cb.out, ansiDim...)
				}
				cb.out = append(cb.out, '[')
				cb.out = append(cb.out, ch...)
				cb.out = append(cb.out, ']')
				if h.color {
					cb.out = append(cb.out, ansiReset...)
				}
				cb.out = append(cb.out, ' ')
			}
			break
		}
	}

	if h.color {
		cb.out = append(cb.out, ansiBold...)
	}
	cb.out = append(cb.out, strings.TrimSpace(r.Message)...)
	if h.color {
		cb.out = append(cb.out, ansiReset...)
	}

	cb.out = appendFields(cb.out, cb.attrs, h.color)

	if h.opts.AddSource && r.PC != 0 {
		fs := runtime.CallersFrames([]uintptr{r.PC})
		f, _ := fs.Next()
		if f.File != "" {
			cb.out = append(cb.out, ' ')
			if h.color {
				cb.out = append(cb.out, ansiDim...)
			}
			cb.out = append(cb.out, shortSource(f.File)...)
			cb.out = append(cb.out, ':')
			cb.out = strconv.AppendInt(cb.out, int64(f.Line), 10)
			if h.color {
				cb.out = append(cb.out, ansiReset...)
			}
		}
	}

	cb.out = append(cb.out, '\n')

	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := h.w.Write(cb.out)
	return err
}

func levelTag(l slog.Level) string {
	switch {
	case l >= slog.LevelError:
		return "ERROR"
	case l >= slog.LevelWarn:
		return "WARN "
	case l >= slog.LevelInfo:
		return "INFO "
	default:
		return "DEBUG"
	}
}

var fieldOrder = []string{
	"remote", "method", "path", "status", "dur_ms", "request_id",
	"ingress", "engine", "pack_mode", "fallback_reason", "mode", "attempt", "restarts", "delay", "reason",
	"addr", "listen", "version", "channels", "config", "db", "admin",
	"proxies", "egress_default", "playlist_policy",
	"detail", "prefer_height", "input", "mpd_ms", "total_ms",
	"err", "error", "panic", "stderr", "signal",
}

var fieldOrderRank map[string]int

func init() {
	fieldOrderRank = make(map[string]int, len(fieldOrder))
	for i, name := range fieldOrder {
		fieldOrderRank[name] = i
	}
}

func attrLess(a, b flatAttr) bool {
	ra, oka := fieldOrderRank[a.key]
	rb, okb := fieldOrderRank[b.key]
	if oka && okb {
		return ra < rb
	}
	if oka != okb {
		return oka
	}
	return a.key < b.key
}

func appendFields(dst []byte, attrs []flatAttr, color bool) []byte {
	if len(attrs) == 0 {
		return dst
	}
	for i := 1; i < len(attrs); i++ {
		j := i
		for j > 0 && attrLess(attrs[j], attrs[j-1]) {
			attrs[j-1], attrs[j] = attrs[j], attrs[j-1]
			j--
		}
	}
	dst = append(dst, "  "...)
	for i, a := range attrs {
		if i > 0 {
			dst = append(dst, ' ')
		}
		dst = appendField(dst, a.key, a.val, color)
	}
	return dst
}

func appendField(dst []byte, key string, val slog.Value, color bool) []byte {
	if color {
		dst = append(dst, ansiDim...)
	}
	dst = append(dst, key...)
	dst = append(dst, '=')
	if color {
		dst = append(dst, ansiReset...)
	}
	if color && (key == "err" || key == "error" || key == "panic") {
		dst = append(dst, ansiRed...)
		dst = appendAttrValue(dst, val)
		dst = append(dst, ansiReset...)
		return dst
	}
	return appendAttrValue(dst, val)
}

func needsQuote(s string) bool {
	if s == "" {
		return true
	}
	for _, r := range s {
		if r <= ' ' || r == '=' || r == '"' || r == '\\' {
			return true
		}
	}
	return false
}

func appendQuotedIfNeeded(dst []byte, s string) []byte {
	if s == "" {
		return append(dst, `""`...)
	}
	if needsQuote(s) {
		return strconv.AppendQuote(dst, s)
	}
	return append(dst, s...)
}

func appendAttrValue(dst []byte, v slog.Value) []byte {
	switch v.Kind() {
	case slog.KindString:
		return appendQuotedIfNeeded(dst, v.String())
	case slog.KindInt64:
		return strconv.AppendInt(dst, v.Int64(), 10)
	case slog.KindUint64:
		return strconv.AppendUint(dst, v.Uint64(), 10)
	case slog.KindFloat64:
		return strconv.AppendFloat(dst, v.Float64(), 'f', -1, 64)
	case slog.KindBool:
		if v.Bool() {
			return append(dst, "true"...)
		}
		return append(dst, "false"...)
	case slog.KindDuration:
		return appendQuotedIfNeeded(dst, v.Duration().String())
	case slog.KindTime:
		return v.Time().AppendFormat(dst, time.RFC3339)
	case slog.KindAny:
		if err, ok := v.Any().(error); ok && err != nil {
			return appendQuotedIfNeeded(dst, err.Error())
		}
		return appendQuotedIfNeeded(dst, fmt.Sprint(v.Any()))
	default:
		return appendQuotedIfNeeded(dst, v.String())
	}
}

func valueString(v slog.Value) string {
	switch v.Kind() {
	case slog.KindString:
		return v.String()
	case slog.KindInt64:
		return strconv.FormatInt(v.Int64(), 10)
	case slog.KindUint64:
		return strconv.FormatUint(v.Uint64(), 10)
	case slog.KindFloat64:
		return strconv.FormatFloat(v.Float64(), 'f', -1, 64)
	case slog.KindBool:
		if v.Bool() {
			return "true"
		}
		return "false"
	case slog.KindDuration:
		return v.Duration().String()
	case slog.KindTime:
		return v.Time().Format(time.RFC3339)
	case slog.KindAny:
		if err, ok := v.Any().(error); ok && err != nil {
			return err.Error()
		}
		return fmt.Sprint(v.Any())
	default:
		return v.String()
	}
}

func shortSource(file string) string {
	n := 0
	for i := len(file) - 1; i >= 0; i-- {
		if file[i] == '/' {
			n++
			if n == 2 {
				return file[i+1:]
			}
		}
	}
	return file
}
