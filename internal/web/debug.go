package web

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

type debugRecord struct {
	ID           string    `json:"id"`
	RequestID    string    `json:"requestId,omitempty"`
	At           time.Time `json:"at"`
	Path         string    `json:"path"`
	Method       string    `json:"method"`
	Status       int       `json:"status"`
	Level        string    `json:"level"`
	DurationMS   int64     `json:"durationMs"`
	InputTokens  *int      `json:"inputTokens"`
	OutputTokens *int      `json:"outputTokens"`
	TokenSource  string    `json:"tokenSource"`
	CacheHit     *bool     `json:"cacheHit"`
	CacheSource  string    `json:"cacheSource"`
	Client       any       `json:"client"`
	Upstream     any       `json:"upstream"`
	Gateway      any       `json:"gateway"`
}
type debugStore struct {
	mu      sync.RWMutex
	records []debugRecord
	path    string
}

func openDebugStore() *debugStore {
	p := strings.TrimSpace(os.Getenv("M365_DEBUG_LOG"))
	if p == "" {
		if dir := strings.TrimSpace(os.Getenv("M365_DATA_DIR")); dir != "" {
			p = filepath.Join(dir, "debug-logs.jsonl")
		} else {
			p = "debug-logs.jsonl"
		}
	}
	return &debugStore{path: p}
}

var sensitiveKeys = map[string]bool{
	"api_key": true, "apikey": true, "accesstoken": true, "authorization": true,
	"access_token": true, "refreshtoken": true, "refresh_token": true,
	"clientsecret": true, "client_secret": true, "password": true, "current_password": true,
	"new_password": true, "token": true, "bearer": true, "session_key": true,
	"secret": true, "next_token": true, "pkce_verifier": true, "code_verifier": true,
	"sessionkey": true, "nexttoken": true, "pkceverifier": true, "codeverifier": true,
	"currentpassword": true, "newpassword": true,
}

func redactBody(b []byte) any {
	var v any
	if json.Unmarshal(b, &v) != nil {
		return string(b)
	}
	redactValue(v)
	return v
}

func redactValue(v any) {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			if sensitiveKeys[strings.ToLower(k)] {
				if _, isNested := val.(map[string]any); isNested {
					redactValue(val)
				} else {
					x[k] = "[redacted]"
				}
			} else {
				redactValue(val)
			}
		}
	case []any:
		for _, e := range x {
			redactValue(e)
		}
	}
}
func debugLevel(status int) string {
	if status >= 500 {
		return "error"
	}
	if status >= 400 {
		return "warn"
	}
	return "info"
}
func debugLevelRank(level string) int {
	switch level {
	case "debug":
		return 0
	case "info":
		return 1
	case "warn":
		return 2
	case "error":
		return 3
	case "silent":
		return 4
	}
	return 1
}
func (d *debugStore) add(r debugRecord) {
	configured := currentSettings().LogLevel
	if configured == "silent" || debugLevelRank(r.Level) < debugLevelRank(configured) {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.records = append(d.records, r)
	if len(d.records) > 500 {
		d.records = d.records[len(d.records)-500:]
	}
	if e := os.MkdirAll(filepath.Dir(d.path), 0700); e != nil {
		log.Printf("[debug] create directory: %v", e)
		return
	}
	const maxLogBytes = 5 << 20
	if info, err := os.Stat(d.path); err == nil && info.Size() >= maxLogBytes {
		_ = os.Remove(d.path + ".2")
		_ = os.Rename(d.path+".1", d.path+".2")
		if err := os.Rename(d.path, d.path+".1"); err != nil {
			log.Printf("[debug] rotate: %v", err)
			return
		}
	}
	if f, e := os.OpenFile(d.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600); e == nil {
		b, _ := json.Marshal(r)
		if _, err := f.Write(append(b, '\n')); err != nil {
			log.Printf("[debug] write: %v", err)
		}
		_ = f.Close()
	} else {
		log.Printf("[debug] open: %v", e)
	}
}
func (d *debugStore) list() []debugRecord {
	d.mu.RLock()
	defer d.mu.RUnlock()
	o := append([]debugRecord(nil), d.records...)
	for i, j := 0, len(o)-1; i < j; i, j = i+1, j-1 {
		o[i], o[j] = o[j], o[i]
	}
	return o
}
func (d *debugStore) get(id string) (debugRecord, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	for _, r := range d.records {
		if r.ID == id {
			return r, true
		}
	}
	return debugRecord{}, false
}

// Bound the diagnostic snapshot, not the forwarded request.
const maxDebugCaptureBytes = 256 << 10

type limitedBuffer struct {
	bytes.Buffer
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.Len() >= maxDebugCaptureBytes {
		b.truncated = true
		return len(p), nil
	}
	if len(p) > maxDebugCaptureBytes-b.Len() {
		_, _ = b.Buffer.Write(p[:maxDebugCaptureBytes-b.Len()])
		b.truncated = true
		return len(p), nil
	}
	return b.Buffer.Write(p)
}

type captureWriter struct {
	http.ResponseWriter
	status       int
	body         limitedBuffer
	capture      bool
	bytesWritten int
}

func (c *captureWriter) WriteHeader(s int) {
	if c.status == 0 {
		c.status = s
		c.ResponseWriter.WriteHeader(s)
	}
}
func (c *captureWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }
func (c *captureWriter) Flush() {
	if c.status == 0 {
		c.status = 200
	}
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
func (c *captureWriter) Header() http.Header { return c.ResponseWriter.Header() }
func (c *captureWriter) Write(b []byte) (int, error) {
	if c.status == 0 {
		c.status = 200
	}
	c.bytesWritten += len(b)
	if c.capture {
		c.body.Write(b)
	}
	return c.ResponseWriter.Write(b)
}
func (s *Server) debugMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.debug == nil || !strings.HasPrefix(r.URL.Path, "/v1/") {
			next.ServeHTTP(w, r)
			return
		}
		logLevel := currentSettings().LogLevel
		if logLevel == "silent" || debugLevelRank(logLevel) > debugLevelRank("debug") {
			next.ServeHTTP(w, r)
			return
		}
		capture := os.Getenv("M365_DEBUG_CAPTURE_CONTENT") == "1" || strings.EqualFold(os.Getenv("M365_DEBUG_CAPTURE_CONTENT"), "true")
		var in limitedBuffer
		if capture && r.Body != nil {
			r.Body = &debugRequestBody{Reader: io.TeeReader(r.Body, &in), Closer: r.Body}
		}
		cw := &captureWriter{ResponseWriter: w, capture: capture}
		trace := &agentTrace{Capture: capture, Remaining: maxDebugCaptureBytes}
		r = r.WithContext(context.WithValue(r.Context(), traceContextKey{}, trace))
		start := time.Now()
		next.ServeHTTP(cw, r)
		status := cw.status
		if status == 0 {
			status = 200
		}
		client := map[string]any{"content_captured": capture, "content_length": r.ContentLength}
		gateway := map[string]any{"content_captured": capture, "response_bytes": cw.bytesWritten}
		if capture {
			client["body"] = safeDebugSnapshot(in.Bytes(), in.truncated)
			gateway["body"] = safeDebugSnapshot(cw.body.Bytes(), cw.body.truncated)
		}
		rec := debugRecord{ID: "dbg_" + uuid.NewString(), RequestID: requestIDFrom(r), At: start, Level: debugLevel(status), Path: r.URL.Path, Method: r.Method, Status: status, DurationMS: time.Since(start).Milliseconds(), TokenSource: "unavailable_from_chathub", CacheSource: "not_reported_by_upstream", Client: client, Gateway: gateway, Upstream: map[string]any{"captured": true, "events": trace.snapshot()}}
		s.debug.add(rec)
	})
}
func (s *Server) debugList(w http.ResponseWriter, r *http.Request) {
	jsonOut(w, map[string]any{"records": s.debug.list()})
}
func (s *Server) debugDetail(w http.ResponseWriter, r *http.Request) {
	if x, ok := s.debug.get(r.URL.Query().Get("id")); ok {
		jsonOut(w, x)
		return
	}
	writeOpenAIError(w, http.StatusNotFound, "not_found", "not found")
}

type debugRequestBody struct {
	io.Reader
	io.Closer
}

// Do not retain invalid/truncated JSON or raw SSE as unredacted text. SSE
// frames are parsed and redacted independently. Free-form message content can
// still contain private information; opt-in captures are for local diagnosis.
func safeDebugSnapshot(b []byte, truncated bool) any {
	if truncated {
		return map[string]any{"truncated": true, "captured_bytes": len(b)}
	}
	var v any
	if json.Unmarshal(b, &v) == nil {
		redactValue(v)
		return v
	}
	var frames []any
	for _, line := range strings.Split(string(b), "\n") {
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "[DONE]" {
			frames = append(frames, payload)
			continue
		}
		if json.Unmarshal([]byte(payload), &v) == nil {
			redactValue(v)
			frames = append(frames, v)
		}
	}
	if len(frames) > 0 {
		return frames
	}
	return map[string]any{"captured_bytes": len(b), "unsupported_format": true}
}
