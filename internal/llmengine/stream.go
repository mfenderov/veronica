package llmengine

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

const sseReadBufferBytes = 32 * 1024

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

type sseParser struct {
	buf   []byte
	usage usageStats
}

type sseEnvelope struct {
	Type    string `json:"type"`
	Message *struct {
		Usage *usagePayload `json:"usage"`
	} `json:"message"`
	Usage *usagePayload `json:"usage"`
}

func (p *sseParser) feed(chunk []byte) {
	p.buf = append(p.buf, chunk...)
	for {
		index := bytes.IndexByte(p.buf, '\n')
		if index < 0 {
			return
		}
		line := strings.TrimSuffix(string(p.buf[:index]), "\r")
		p.buf = p.buf[index+1:]
		p.handleLine(line)
	}
}

func (p *sseParser) handleLine(line string) {
	payload, ok := strings.CutPrefix(line, "data:")
	if !ok {
		return
	}
	payload = strings.TrimSpace(payload)
	if payload == "" || payload == "[DONE]" {
		return
	}
	var event sseEnvelope
	if err := json.Unmarshal([]byte(payload), &event); err != nil {
		return
	}
	p.apply(event)
}

func (p *sseParser) apply(event sseEnvelope) {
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

type streamResult struct {
	usage  usageStats
	ttftMs int64
}

func streamSSE(w http.ResponseWriter, body io.Reader, started time.Time, now func() time.Time) (streamResult, error) {
	buffer := make([]byte, sseReadBufferBytes)
	parser := &sseParser{}
	result := streamResult{}
	firstChunk := true
	for {
		n, readErr := body.Read(buffer)
		if n > 0 {
			if firstChunk {
				result.ttftMs = now().Sub(started).Milliseconds()
				firstChunk = false
			}
			_, _ = w.Write(buffer[:n])
			flushWriter(w)
			parser.feed(buffer[:n])
		}
		if readErr != nil {
			result.usage = parser.usage
			if errors.Is(readErr, io.EOF) {
				return result, nil
			}
			return result, readErr
		}
	}
}

func flushWriter(w http.ResponseWriter) {
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

func isEventStream(contentType string) bool {
	return strings.Contains(strings.ToLower(contentType), "text/event-stream")
}
