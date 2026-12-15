package main

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

const maxHTTPCacheEntries = 128

type cachedPayload struct {
	etag string
	raw  []byte
	gz   []byte
}

type responseCache struct {
	mu      sync.RWMutex
	entries map[string]cachedPayload
}

var (
	processBootID = newBootID()
	httpCache     = &responseCache{
		entries: make(map[string]cachedPayload, maxHTTPCacheEntries),
	}
	gzipWriterPool = sync.Pool{
		New: func() any {
			w, _ := gzip.NewWriterLevel(nil, gzip.BestSpeed)
			return w
		},
	}
)

func newBootID() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "boot0"
	}
	return hex.EncodeToString(b[:])
}

func makeETag(format string, args ...any) string {
	return fmt.Sprintf(`W/"%s-%s"`, processBootID, fmt.Sprintf(format, args...))
}

func invalidateHTTPCache() {
	httpCache.mu.Lock()
	if len(httpCache.entries) > 0 {
		clear(httpCache.entries)
	}
	httpCache.mu.Unlock()
}

func acceptsGzip(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept-Encoding"), "gzip")
}

func compressGzip(raw []byte) []byte {
	var buf bytes.Buffer
	buf.Grow(len(raw) / 3)
	gw := gzipWriterPool.Get().(*gzip.Writer)
	gw.Reset(&buf)
	_, _ = gw.Write(raw)
	_ = gw.Close()
	gzipWriterPool.Put(gw)
	return buf.Bytes()
}

func writeJSONBytes(w http.ResponseWriter, r *http.Request, etag string, raw, gz []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Vary", "Accept-Encoding")
	if etag != "" {
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", "no-cache")
	}
	if acceptsGzip(r) && len(raw) >= 128 {
		if gz == nil {
			gz = compressGzip(raw)
		}
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Length", strconv.Itoa(len(gz)))
		_, _ = w.Write(gz)
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	_, _ = w.Write(raw)
}

func writeCachedJSON(w http.ResponseWriter, r *http.Request, cacheKey, etag string, build func() (any, error)) error {
	if etag != "" && r.Header.Get("If-None-Match") == etag {
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Vary", "Accept-Encoding")
		w.WriteHeader(http.StatusNotModified)
		return nil
	}

	if cacheKey != "" && etag != "" {
		httpCache.mu.RLock()
		entry, ok := httpCache.entries[cacheKey]
		httpCache.mu.RUnlock()
		if ok && entry.etag == etag {
			writeJSONBytes(w, r, etag, entry.raw, entry.gz)
			return nil
		}
	}

	payload, err := build()
	if err != nil {
		return err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	var gz []byte
	if len(raw) >= 128 {
		gz = compressGzip(raw)
	}

	if cacheKey != "" && etag != "" {
		httpCache.mu.Lock()
		if len(httpCache.entries) >= maxHTTPCacheEntries {
			clear(httpCache.entries)
		}
		httpCache.entries[cacheKey] = cachedPayload{
			etag: etag,
			raw:  raw,
			gz:   gz,
		}
		httpCache.mu.Unlock()
	}

	writeJSONBytes(w, r, etag, raw, gz)
	return nil
}

func writeJSON(w http.ResponseWriter, r *http.Request, payload any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, `{"error":"encoding failed"}`, http.StatusInternalServerError)
		return
	}
	writeJSONBytes(w, r, "", raw, nil)
}
