package web

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strings"
)

type pipeResponseWriter struct {
	h      http.Header
	w      *io.PipeWriter
	status int
}

func (p *pipeResponseWriter) Header() http.Header { return p.h }
func (p *pipeResponseWriter) WriteHeader(n int) {
	if p.status == 0 {
		p.status = n
	}
}
func (p *pipeResponseWriter) Write(b []byte) (int, error) {
	if p.status == 0 {
		p.status = 200
	}
	return p.w.Write(b)
}
func (p *pipeResponseWriter) Flush() {}

type chatToolDelta struct {
	Index    int
	ID, Type string
	Function struct{ Name, Arguments string }
}
type chatDelta struct {
	Keepalive bool            `json:"-"`
	Content   string          `json:"content"`
	Reasoning string          `json:"reasoning_content"`
	Tools     []chatToolDelta `json:"tool_calls"`
}

type adapterFailure struct {
	Status        int
	Code, Message string
}

// Both adapters consume the same Chat Completions stream. Once data has
// started, an error can arrive in-band with HTTP 200, even followed by [DONE].
func relayChatStream(r *http.Request, o oaiReq, chat http.HandlerFunc, onDelta func(chatDelta)) *adapterFailure {
	o.Stream = true
	b, err := json.Marshal(o)
	if err != nil {
		return &adapterFailure{400, "invalid_request_error", "invalid chat request"}
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	inner := r.Clone(ctx)
	inner.Method = http.MethodPost
	inner.Body = io.NopCloser(bytes.NewReader(b))
	inner.ContentLength = int64(len(b))
	pr, pw := io.Pipe()
	defer pr.Close()
	writer := &pipeResponseWriter{h: make(http.Header), w: pw}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer pw.Close()
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("[chat-adapter] internal chat panic: %v", rec)
				_ = pw.CloseWithError(io.ErrUnexpectedEOF)
			}
		}()
		chat(writer, inner)
	}()
	var failure *adapterFailure
	finished, hasOutput := false, false
	scanner := bufio.NewScanner(pr)
	scanner.Buffer(make([]byte, 4096), 2<<20)
	for scanner.Scan() {
		if ctx.Err() != nil {
			break
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, ":") || failure != nil {
			continue
		}
		// Pre-stream HTTP errors are a JSON body without an SSE prefix.
		payload, isData := strings.CutPrefix(line, "data:")
		if !isData && !strings.HasPrefix(line, "{") {
			continue
		}
		payload = strings.TrimSpace(payload)
		if payload == "[DONE]" {
			finished = true
			continue
		}
		var chunk struct {
			Error *struct {
				Type, Message string
				Code          any
			} `json:"error"`
			Choices []struct{ Delta chatDelta } `json:"choices"`
		}
		if json.Unmarshal([]byte(payload), &chunk) != nil {
			failure = &adapterFailure{502, "invalid_stream", "invalid chat stream data"}
			continue
		}
		if e := chunk.Error; e != nil {
			code, _ := e.Code.(string)
			failure = &adapterFailure{502, firstNonEmpty(code, e.Type, "upstream_error"), sanitizePublicInternalText(firstNonEmpty(e.Message, "upstream request failed"))}
			continue
		}
		if !finished && len(chunk.Choices) > 0 {
			delta := chunk.Choices[0].Delta
			hasOutput = hasOutput || len(delta.Tools) > 0 || strings.TrimSpace(delta.Content) != ""
			onDelta(delta)
		}
	}
	// On a scan limit or disconnect, release a producer blocked on a pipe
	// write before waiting for its final HTTP status.
	if scanner.Err() != nil || ctx.Err() != nil {
		cancel()
		_ = pr.Close()
	}
	<-done
	if writer.status >= http.StatusBadRequest {
		if failure == nil {
			failure = &adapterFailure{writer.status, "upstream_error", "inner chat request failed"}
		}
		failure.Status = writer.status
	}
	if failure == nil && (scanner.Err() != nil || !finished) {
		failure = &adapterFailure{502, "incomplete_stream", "chat stream ended before completion"}
	}
	if failure == nil && !hasOutput {
		failure = &adapterFailure{502, "empty_upstream_response", "ChatHub returned no text or tool call"}
	}
	return failure
}

// Production adapters call the common engine with a decoded request and typed
// events. The SSE relay is retained for compatibility/replay test fixtures.
func (s *Server) relayAgentStream(r *http.Request, o oaiReq, chat http.HandlerFunc, onDelta func(chatDelta)) *adapterFailure {
	if chat != nil {
		return relayChatStream(r, o, chat, onDelta)
	}
	o.Stream = true
	w := newDirectAgentWriter(r.Context(), onDelta)
	s.serveAgent(w, r, o, 0)
	return w.streamFailure()
}
