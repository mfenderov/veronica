package llmengine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

const (
	sseReadBufferBytes       = 32 * 1024
	maxSSELineBytes          = 1 << 20
	defaultIdleTimeoutValue  = 120 * time.Second
	defaultPreambleMaxEvents = 64
	defaultPreambleMaxBytes  = 256 * 1024
	statusOverloaded         = 529
)

const (
	sseErrorFrame   = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"upstream stream interrupted\"}}\n\n"
	sseRestartFrame = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"server restarting\"}}\n\n"
)

var errIdleTimeout = errors.New("upstream stream idle timeout")

func idleTimeoutOrDefault(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return defaultIdleTimeoutValue
	}
	return timeout
}

func preambleMaxEventsOrDefault(limit int) int {
	if limit <= 0 {
		return defaultPreambleMaxEvents
	}
	return limit
}

func preambleMaxBytesOrDefault(limit int) int {
	if limit <= 0 {
		return defaultPreambleMaxBytes
	}
	return limit
}

type usageStats struct {
	inputTokens       int64
	cachedInputTokens int64
	cacheWriteTokens  int64
	outputTokens      int64
	inputSeen         bool
	outputSeen        bool
}

func (u *usageStats) inputUnreported() bool  { return !u.inputSeen }
func (u *usageStats) outputUnreported() bool { return !u.outputSeen }

func (u *usageStats) applyTo(entry *llmdomain.RequestLog) {
	entry.InputTokens = u.inputTokens
	entry.CachedInputTokens = u.cachedInputTokens
	entry.CacheWriteTokens = u.cacheWriteTokens
	entry.OutputTokens = u.outputTokens
	entry.InputUnreported = u.inputUnreported()
	entry.OutputUnreported = u.outputUnreported()
}

type usagePayload struct {
	InputTokens              *int64 `json:"input_tokens"`
	CacheReadInputTokens     *int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens"`
	OutputTokens             *int64 `json:"output_tokens"`
}

func (u *usageStats) applyInput(p *usagePayload) {
	if p.InputTokens != nil {
		u.inputTokens = *p.InputTokens
		u.inputSeen = true
	}
	if p.CacheReadInputTokens != nil {
		u.cachedInputTokens = *p.CacheReadInputTokens
		u.inputSeen = true
	}
	if p.CacheCreationInputTokens != nil {
		u.cacheWriteTokens = *p.CacheCreationInputTokens
		u.inputSeen = true
	}
}

func (u *usageStats) applyOutput(p *usagePayload) {
	if p.OutputTokens != nil {
		u.outputTokens = *p.OutputTokens
		u.outputSeen = true
	}
}

func parseUsageJSON(body []byte) usageStats {
	var payload struct {
		Usage *usagePayload `json:"usage"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || payload.Usage == nil {
		return usageStats{}
	}
	var usage usageStats
	usage.applyInput(payload.Usage)
	usage.applyOutput(payload.Usage)
	return usage
}

type ssePrecommitError struct {
	ErrorType string
}

type sseErrorPayload struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

type sseEnvelope struct {
	Type    string           `json:"type"`
	Delta   json.RawMessage  `json:"delta"`
	Error   *sseErrorPayload `json:"error"`
	Message *struct {
		Usage *usagePayload `json:"usage"`
	} `json:"message"`
	Usage *usagePayload `json:"usage"`
}

type sseParser struct {
	pending        []byte
	lineOverflow   bool
	eventName      string
	eventFields    bool
	events         int
	usage          usageStats
	contentSeen    bool
	terminal       bool
	precommitError *ssePrecommitError
}

func (p *sseParser) feed(chunk []byte) {
	for len(chunk) > 0 {
		index := bytes.IndexByte(chunk, '\n')
		if index < 0 {
			p.appendPending(chunk)
			return
		}
		if p.lineOverflow || len(p.pending)+index > maxSSELineBytes {
			p.resetLine()
		} else {
			line := append(p.pending, chunk[:index]...)
			p.pending = p.pending[:0]
			p.handleLine(strings.TrimSuffix(string(line), "\r"))
		}
		chunk = chunk[index+1:]
	}
}

func (p *sseParser) appendPending(part []byte) {
	if p.lineOverflow || len(p.pending)+len(part) > maxSSELineBytes {
		p.lineOverflow = true
		p.pending = p.pending[:0]
		return
	}
	p.pending = append(p.pending, part...)
}

func (p *sseParser) resetLine() {
	p.lineOverflow = false
	p.pending = p.pending[:0]
}

func (p *sseParser) handleLine(line string) {
	switch {
	case line == "":
		p.finishEvent()
	case strings.HasPrefix(line, "event:"):
		p.eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		p.eventFields = true
	case strings.HasPrefix(line, "data:"):
		p.eventFields = true
		p.handleData(strings.TrimSpace(strings.TrimPrefix(line, "data:")))
	}
}

func (p *sseParser) finishEvent() {
	if p.eventName == "error" {
		p.recordPrecommitError("")
	}
	if p.eventFields {
		p.events++
	}
	p.eventName = ""
	p.eventFields = false
}

func (p *sseParser) handleData(payload string) {
	if payload == "" {
		return
	}
	if payload == "[DONE]" {
		p.terminal = true
		return
	}
	var event sseEnvelope
	if err := json.Unmarshal([]byte(payload), &event); err != nil {
		return
	}
	p.apply(event)
}

func (p *sseParser) apply(event sseEnvelope) {
	p.applyUsage(event)
	if event.Type == "error" || p.eventName == "error" {
		errorType := ""
		if event.Error != nil {
			errorType = event.Error.Type
		}
		p.recordPrecommitError(errorType)
	}
	if event.Type == "content_block_delta" && hasNonEmptyObject(event.Delta) {
		p.contentSeen = true
	}
	if event.Type == "message_stop" {
		p.terminal = true
	}
}

func (p *sseParser) applyUsage(event sseEnvelope) {
	switch event.Type {
	case "message_start":
		if event.Message != nil && event.Message.Usage != nil {
			p.usage.applyInput(event.Message.Usage)
		}
	case "message_delta":
		if event.Usage != nil {
			p.usage.applyOutput(event.Usage)
		}
	}
}

func (p *sseParser) recordPrecommitError(errorType string) {
	if p.contentSeen || p.precommitError != nil {
		return
	}
	p.precommitError = &ssePrecommitError{ErrorType: errorType}
}

func hasNonEmptyObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return false
	}
	return len(fields) > 0
}

type streamFailureKind int

const (
	streamFailureInBand streamFailureKind = iota
	streamFailureEmpty
	streamFailureReadError
	streamFailureTimeout
)

type streamPrecommitFailure struct {
	kind      streamFailureKind
	class     llmdomain.FailureClass
	errorType string
	usage     usageStats
}

type streamOutcome struct {
	committed bool
	canceled  bool
	failure   *streamPrecommitFailure
}

type streamSession struct {
	engine    *Engine
	r         *http.Request
	w         http.ResponseWriter
	req       *preparedRequest
	res       *attemptResult
	parser    *sseParser
	buffered  []byte
	committed bool
	ttftMs    int64
	drain     *activeStream
}

func (e *Engine) streamResponse(w http.ResponseWriter, r *http.Request, req *preparedRequest, res *attemptResult) streamOutcome {
	defer res.stopTTFT()
	session := &streamSession{
		engine: e,
		r:      r,
		w:      w,
		req:    req,
		res:    res,
		parser: &sseParser{},
	}
	defer session.releaseDrain()
	reader := newIdleTimeoutReader(res.body, e.idleTimeout, res.cancel)
	buffer := make([]byte, sseReadBufferBytes)
	for {
		n, err := reader.Read(buffer)
		if n > 0 {
			if outcome := session.handleChunk(buffer[:n]); outcome != nil {
				return *outcome
			}
		}
		if err != nil {
			return *session.handleReadEnd(reader.timedOut(), err)
		}
	}
}

func (s *streamSession) handleChunk(chunk []byte) *streamOutcome {
	if s.committed {
		return s.forwardChunk(chunk)
	}
	s.buffered = append(s.buffered, chunk...)
	s.parser.feed(chunk)
	if failure := s.parser.precommitError; failure != nil {
		return s.precommitOutcome(streamFailureInBand, classifyInBandError(failure.ErrorType), failure.ErrorType)
	}
	if s.parser.contentSeen || s.preambleCapsExceeded() {
		return s.commit()
	}
	return nil
}

func (s *streamSession) preambleCapsExceeded() bool {
	return s.parser.events >= s.engine.preambleMaxEvents || len(s.buffered) >= s.engine.preambleMaxBytes
}

func (s *streamSession) commit() *streamOutcome {
	s.res.stopTTFT()
	s.committed = true
	s.ttftMs = s.engine.now().Sub(s.res.rec.started).Milliseconds()
	if !s.parser.terminal {
		s.registerDrain()
	}
	s.writeStreamHeaders()
	s.w.WriteHeader(http.StatusOK)
	_, _ = s.w.Write(s.buffered)
	flushWriter(s.w)
	s.buffered = nil
	if s.parser.terminal {
		return s.finishPostCommit("")
	}
	return nil
}

func (s *streamSession) registerDrain() {
	s.drain = s.engine.streams.begin(func() {
		if s.res.cancel != nil {
			s.res.cancel()
		}
	})
}

func (s *streamSession) releaseDrain() {
	if s.drain == nil {
		return
	}
	s.engine.streams.end(s.drain)
	s.drain = nil
}

func (s *streamSession) writeStreamHeaders() {
	s.w.Header().Set("Content-Type", s.res.response.Header.Get("Content-Type"))
	s.w.Header().Set("Cache-Control", "no-store")
	s.w.Header().Set("X-Accel-Buffering", "no")
}

func (s *streamSession) forwardChunk(chunk []byte) *streamOutcome {
	s.parser.feed(chunk)
	_, _ = s.w.Write(chunk)
	flushWriter(s.w)
	if s.parser.terminal {
		return s.finishPostCommit("")
	}
	return nil
}

func (s *streamSession) handleReadEnd(timedOut bool, err error) *streamOutcome {
	if !s.committed {
		return s.handlePreCommitEnd(timedOut, err)
	}
	if s.drainAborted() {
		return s.failPostCommitWithFrame(llmdomain.FailureStreamTruncated, sseRestartFrame)
	}
	if s.r.Context().Err() != nil {
		return s.failPostCommit(llmdomain.FailureClientCanceled, false)
	}
	if timedOut {
		return s.failPostCommit(llmdomain.FailureIdleTimeout, true)
	}
	return s.failPostCommit(llmdomain.FailureStreamTruncated, true)
}

func (s *streamSession) drainAborted() bool {
	return s.drain != nil && s.drain.aborted.Load() && !s.parser.terminal
}

func (s *streamSession) handlePreCommitEnd(timedOut bool, err error) *streamOutcome {
	ttftFired := s.res.stopTTFT()
	if s.r.Context().Err() != nil {
		s.res.closeBody()
		return &streamOutcome{canceled: true}
	}
	if timedOut || ttftFired || s.res.attemptCanceled() {
		return s.precommitOutcome(streamFailureTimeout, llmdomain.FailureTransient, "")
	}
	if errors.Is(err, io.EOF) {
		return s.precommitOutcome(streamFailureEmpty, llmdomain.FailureTransient, "")
	}
	return s.precommitOutcome(streamFailureReadError, llmdomain.FailureTransient, "")
}

func (s *streamSession) precommitOutcome(kind streamFailureKind, class llmdomain.FailureClass, errorType string) *streamOutcome {
	s.res.stopTTFT()
	s.res.closeBody()
	return &streamOutcome{failure: &streamPrecommitFailure{
		kind:      kind,
		class:     class,
		errorType: errorType,
		usage:     s.parser.usage,
	}}
}

func (s *streamSession) failPostCommit(class llmdomain.FailureClass, writeErrorFrame bool) *streamOutcome {
	if writeErrorFrame {
		return s.failPostCommitWithFrame(class, sseErrorFrame)
	}
	return s.finishPostCommit(class)
}

func (s *streamSession) failPostCommitWithFrame(class llmdomain.FailureClass, frame string) *streamOutcome {
	_, _ = io.WriteString(s.w, frame)
	flushWriter(s.w)
	return s.finishPostCommit(class)
}

func (s *streamSession) finishPostCommit(class llmdomain.FailureClass) *streamOutcome {
	s.res.closeBody()
	durationMs := s.engine.now().Sub(s.res.rec.started).Milliseconds()
	entry := s.engine.newLogEntry(s.req, s.res.rec, durationMs)
	entry.StatusCode = http.StatusOK
	entry.FailureClass = class
	entry.TTFTMs = s.ttftMs
	entry.UpstreamRequestID = upstreamRequestID(s.res.response.Header)
	s.parser.usage.applyTo(&entry)
	s.engine.logAttempt(s.r.Context(), entry)
	return &streamOutcome{committed: true}
}

func classifyInBandError(errorType string) llmdomain.FailureClass {
	switch errorType {
	case "authentication_error":
		return llmdomain.FailureAuthInvalid
	case "rate_limit_error":
		return llmdomain.FailureRateLimit
	case "invalid_request_error":
		return llmdomain.FailureCallerFault
	default:
		return llmdomain.FailureTransient
	}
}

func streamTerminalError(failure *streamPrecommitFailure) (int, string, string) {
	switch failure.kind {
	case streamFailureTimeout:
		return http.StatusServiceUnavailable, errorTypeAPI, "upstream stream timeout"
	case streamFailureEmpty:
		return http.StatusBadGateway, errorTypeAPI, "upstream stream empty"
	case streamFailureReadError:
		return http.StatusBadGateway, errorTypeAPI, "upstream stream interrupted"
	default:
		return inBandErrorMapping(failure.errorType)
	}
}

func inBandErrorMapping(errorType string) (int, string, string) {
	switch errorType {
	case "overloaded_error":
		return statusOverloaded, "overloaded_error", "upstream overloaded"
	case "authentication_error":
		return http.StatusUnauthorized, errorTypeAuthentication, "upstream authentication failed"
	case "rate_limit_error":
		return http.StatusTooManyRequests, errorTypeRateLimit, "upstream rate limited"
	case "invalid_request_error":
		return http.StatusBadRequest, errorTypeInvalidRequest, "upstream rejected request"
	default:
		return http.StatusBadGateway, errorTypeAPI, "upstream error"
	}
}

type idleTimeoutReader struct {
	body    io.ReadCloser
	timeout time.Duration
	cancel  context.CancelFunc
	expired atomic.Bool
}

func newIdleTimeoutReader(body io.ReadCloser, timeout time.Duration, cancel context.CancelFunc) *idleTimeoutReader {
	return &idleTimeoutReader{body: body, timeout: timeout, cancel: cancel}
}

func (r *idleTimeoutReader) Read(p []byte) (int, error) {
	done := make(chan struct{})
	timer := time.AfterFunc(r.timeout, func() {
		r.expired.Store(true)
		_ = r.body.Close()
		r.cancel()
		close(done)
	})
	n, err := r.body.Read(p)
	if !timer.Stop() {
		<-done
	}
	if r.expired.Load() {
		return 0, errIdleTimeout
	}
	return n, err
}

func (r *idleTimeoutReader) timedOut() bool { return r.expired.Load() }

func flushWriter(w http.ResponseWriter) {
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

func isEventStream(contentType string) bool {
	return strings.Contains(strings.ToLower(contentType), "text/event-stream")
}
