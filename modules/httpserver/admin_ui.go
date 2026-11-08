//go:build !lite

package httpserver

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
)

//go:embed admin/index.html admin/assets/*
var adminFiles embed.FS

var (
	compressedAssets sync.Map
	adminAssetsFS    = sync.OnceValues(func() (fs.FS, error) {
		return fs.Sub(adminFiles, "admin/assets")
	})
	adminIndexHTML = sync.OnceValues(func() ([]byte, error) {
		return adminFiles.ReadFile("admin/index.html")
	})
	hdrHTMLUTF8      = []string{"text/html; charset=utf-8"}
	hdrContentGzip   = []string{"gzip"}
	hdrVaryAcceptEnc = []string{"Accept-Encoding"}
	hdrAssetNoCache  = []string{"no-cache"}
)

type compressedAsset struct {
	body []byte
	etag string
	kind string
}

func (s *Server) handleAdminUI(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/admin/assets/") {
		assets, err := adminAssetsFS()
		if err != nil {
			http.NotFound(w, r)
			return
		}
		name := strings.TrimPrefix(path.Clean(r.URL.Path), "/admin/assets/")
		if name == "" || name == "." || strings.Contains(name, "..") {
			http.NotFound(w, r)
			return
		}
		if acceptsGzip(r) {
			if asset, ok := compressibleAsset(assets, name); ok {
				serveCompressed(w, r, asset)
				return
			}
		}
		http.ServeFileFS(w, r, assets, name)
		return
	}

	body, err := adminIndexHTML()
	if err != nil {
		http.Error(w, "admin unavailable", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h["Content-Type"] = hdrHTMLUTF8
	h["Cache-Control"] = hdrNoStore
	_, _ = w.Write(body)
}

func compressibleType(name string) string {
	ext := path.Ext(name)
	switch ext {
	case ".js", ".mjs", ".css", ".json", ".svg", ".map", ".html", ".txt":
		return mime.TypeByExtension(ext)
	default:
		return ""
	}
}

func compressibleAsset(assets fs.FS, name string) (compressedAsset, bool) {
	if cached, ok := compressedAssets.Load(name); ok {
		asset, ok := cached.(compressedAsset)
		return asset, ok
	}
	kind := compressibleType(name)
	if kind == "" {
		return compressedAsset{}, false
	}
	raw, err := fs.ReadFile(assets, name)
	if err != nil {
		return compressedAsset{}, false
	}
	var buffer bytes.Buffer
	writer, err := gzip.NewWriterLevel(&buffer, gzip.BestCompression)
	if err != nil {
		return compressedAsset{}, false
	}
	if _, err := writer.Write(raw); err != nil {
		return compressedAsset{}, false
	}
	if err := writer.Close(); err != nil {
		return compressedAsset{}, false
	}
	if buffer.Len() >= len(raw) {
		return compressedAsset{}, false
	}
	sum := sha256.Sum256(raw)
	asset := compressedAsset{
		body: buffer.Bytes(),
		etag: `"` + hex.EncodeToString(sum[:16]) + `"`,
		kind: kind,
	}
	compressedAssets.Store(name, asset)
	return asset, true
}

func serveCompressed(w http.ResponseWriter, r *http.Request, asset compressedAsset) {
	header := w.Header()
	header.Set("Content-Type", asset.kind)
	header["Content-Encoding"] = hdrContentGzip
	header["Vary"] = hdrVaryAcceptEnc
	header.Set("ETag", asset.etag)
	header["Cache-Control"] = hdrAssetNoCache
	if matchesETag(r.Header.Get("If-None-Match"), asset.etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	header.Set("Content-Length", strconv.Itoa(len(asset.body)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(asset.body)
	}
}

func matchesETag(header, etag string) bool {
	if header == "" {
		return false
	}
	for candidate := range strings.SplitSeq(header, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "*" || strings.TrimPrefix(candidate, "W/") == etag {
			return true
		}
	}
	return false
}

func acceptsGzip(r *http.Request) bool {
	raw := r.Header.Get("Accept-Encoding")
	if raw == "" {
		return false
	}
	for part := range strings.SplitSeq(raw, ",") {
		part = strings.TrimSpace(part)
		name, rest, hasParams := strings.Cut(part, ";")
		if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
			continue
		}
		if !hasParams {
			return true
		}
		for parameter := range strings.SplitSeq(rest, ";") {
			parameter = strings.TrimSpace(parameter)
			if strings.IndexByte(parameter, ' ') >= 0 {
				parameter = strings.ReplaceAll(parameter, " ", "")
			}
			if strings.EqualFold(parameter, "q=0") || strings.EqualFold(parameter, "q=0.0") ||
				strings.EqualFold(parameter, "q=0.00") || strings.EqualFold(parameter, "q=0.000") {
				return false
			}
		}
		return true
	}
	return false
}
