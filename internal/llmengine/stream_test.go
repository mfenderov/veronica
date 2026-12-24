package llmengine

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const sampleSSEStream = `event: message_start
data: {"type":"message_start","message":{"usage":{"input_tokens":10,"cache_read_input_tokens":4,"cache_creation_input_tokens":2}}}

event: message_delta
data: {"type":"message_delta","usage":{"output_tokens":7}}` + "\n\n"

type countingFlusher struct {
	*httptest.ResponseRecorder
	flushes int
}

func (c *countingFlusher) Flush() {
	c.flushes++
	c.ResponseRecorder.Flush()
}

type chunkReader struct {
	chunks [][]byte
	index  int
}

func (c *chunkReader) Read(p []byte) (int, error) {
	if c.index >= len(c.chunks) {
		return 0, io.EOF
	}
	n := copy(p, c.chunks[c.index])
	c.index++
	return n, nil
}

type plainWriter struct {
	recorder *httptest.ResponseRecorder
}

func (p *plainWriter) Header() http.Header         { return p.recorder.Header() }
func (p *plainWriter) Write(b []byte) (int, error) { return p.recorder.Write(b) }
func (p *plainWriter) WriteHeader(status int)      { p.recorder.WriteHeader(status) }

func TestSSEUsageParsing(t *testing.T) {
	t.Parallel()

	parser := &sseParser{}
	data := []byte(sampleSSEStream)
	for i := 0; i < len(data); i += 5 {
		end := min(i+5, len(data))
		parser.feed(data[i:end])
	}

	usage := parser.usage
	if usage.inputTokens != 10 || usage.cachedInputTokens != 4 || usage.cacheWriteTokens != 2 || usage.outputTokens != 7 {
		t.Fatalf("usage = %+v, want input=10 cached=4 cacheWrite=2 output=7", usage)
	}
	if usage.inputUnreported() || usage.outputUnreported() {
		t.Fatalf("unreported flags = input:%v output:%v, want both false", usage.inputUnreported(), usage.outputUnreported())
	}
}

func TestSSEUsageMissingFlags(t *testing.T) {
	t.Parallel()

	parser := &sseParser{}
	parser.feed([]byte("data: {\"type\":\"message_start\",\"message\":{}}\n\ndata: {\"type\":\"message_delta\",\"usage\":{}}\n\n"))

	if parser.usage != (usageStats{}) {
		t.Fatalf("usage = %+v, want zero", parser.usage)
	}
	if !parser.usage.inputUnreported() || !parser.usage.outputUnreported() {
		t.Fatalf("unreported flags = input:%v output:%v, want both true", parser.usage.inputUnreported(), parser.usage.outputUnreported())
	}
}

func TestSSEParserIgnoresNonDataAndInvalidLines(t *testing.T) {
	t.Parallel()

	parser := &sseParser{}
	parser.feed([]byte("event: ping\r\n: keepalive\r\ndata: \r\ndata: [DONE]\r\ndata: not-json\r\ndata: {\"type\":\"message_start\"}\r\ndata: {\"type\":\"message_delta\"}\r\ndata: {\"type\":\"ping\"}\r\n\r\n"))
	if parser.usage != (usageStats{}) {
		t.Fatalf("usage after junk = %+v, want zero", parser.usage)
	}

	parser.feed([]byte("data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10,\"cache_read_input_tokens\":4,\"cache_creation_input_tokens\":2}}}\r\n"))
	parser.feed([]byte("data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":7}}\r\n"))

	if parser.usage.inputTokens != 10 || parser.usage.cachedInputTokens != 4 ||
		parser.usage.cacheWriteTokens != 2 || parser.usage.outputTokens != 7 {
		t.Fatalf("usage after valid events = %+v", parser.usage)
	}
	if parser.usage.inputUnreported() || parser.usage.outputUnreported() {
		t.Fatalf("unreported flags = input:%v output:%v, want both false", parser.usage.inputUnreported(), parser.usage.outputUnreported())
	}
}

func TestParseNonStreamingUsage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		body string
		want usageStats
	}{
		{
			name: "full",
			body: `{"usage":{"input_tokens":10,"cache_read_input_tokens":4,"cache_creation_input_tokens":2,"output_tokens":7}}`,
			want: usageStats{inputTokens: 10, cachedInputTokens: 4, cacheWriteTokens: 2, outputTokens: 7, inputSeen: true, outputSeen: true},
		},
		{"empty object", `{}`, usageStats{}},
		{"empty usage", `{"usage":{}}`, usageStats{}},
		{"null usage", `{"usage":null}`, usageStats{}},
		{"input only", `{"usage":{"input_tokens":3}}`, usageStats{inputTokens: 3, inputSeen: true}},
		{"output only", `{"usage":{"output_tokens":5}}`, usageStats{outputTokens: 5, outputSeen: true}},
		{"invalid json", `not json`, usageStats{}},
		{"array", `[]`, usageStats{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := parseUsageJSON([]byte(tc.body))
			if got != tc.want {
				t.Fatalf("parseUsageJSON(%s) = %+v, want %+v", tc.body, got, tc.want)
			}
		})
	}
}

func TestStreamSSEForwardsAndFlushes(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	clock := newStepClockAt(base, 3*time.Millisecond)
	started := clock.Now()
	first := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10,\"cache_read_input_tokens\":4,\"cache_creation_input_tokens\":2}}}\n\n"
	second := "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":7}}\n\n"
	recorder := httptest.NewRecorder()
	flusher := &countingFlusher{ResponseRecorder: recorder}
	reader := &chunkReader{chunks: [][]byte{[]byte(first), []byte(second)}}

	result, err := streamSSE(flusher, reader, started, clock.Now)
	if err != nil {
		t.Fatalf("streamSSE() error = %v", err)
	}
	if got := recorder.Body.String(); got != first+second {
		t.Errorf("body = %q, want %q", got, first+second)
	}
	if recorder.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", recorder.Code)
	}
	if flusher.flushes != 2 {
		t.Errorf("flushes = %d, want 2", flusher.flushes)
	}
	if result.ttftMs != 3 {
		t.Errorf("ttftMs = %d, want 3", result.ttftMs)
	}
	if result.usage.inputTokens != 10 || result.usage.cachedInputTokens != 4 ||
		result.usage.cacheWriteTokens != 2 || result.usage.outputTokens != 7 {
		t.Errorf("usage = %+v, want input=10 cached=4 cacheWrite=2 output=7", result.usage)
	}
	if result.usage.inputUnreported() || result.usage.outputUnreported() {
		t.Errorf("unreported flags = input:%v output:%v, want both false", result.usage.inputUnreported(), result.usage.outputUnreported())
	}
}

func TestStreamSSEEmptyBody(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	clock := newStepClockAt(base, time.Millisecond)
	started := clock.Now()
	recorder := httptest.NewRecorder()

	result, err := streamSSE(recorder, strings.NewReader(""), started, clock.Now)
	if err != nil {
		t.Fatalf("streamSSE() error = %v", err)
	}
	if result.ttftMs != 0 || result.usage != (usageStats{}) {
		t.Fatalf("result = %+v, want zero result", result)
	}
	if recorder.Body.Len() != 0 {
		t.Fatalf("body = %q, want empty", recorder.Body.String())
	}
}

func TestStreamSSEReadErrorReturnsPartialResult(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	clock := newStepClockAt(base, 2*time.Millisecond)
	started := clock.Now()
	recorder := httptest.NewRecorder()
	prefix := "data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":4}}\n"
	reader := &errorReader{data: []byte(prefix), err: errors.New("stream broke")}

	result, err := streamSSE(recorder, reader, started, clock.Now)
	if err == nil || !strings.Contains(err.Error(), "stream broke") {
		t.Fatalf("streamSSE() error = %v, want stream broke", err)
	}
	if recorder.Body.String() != prefix {
		t.Errorf("body = %q, want %q", recorder.Body.String(), prefix)
	}
	if result.ttftMs != 2 {
		t.Errorf("ttftMs = %d, want 2", result.ttftMs)
	}
	if result.usage.outputTokens != 4 || result.usage.outputUnreported() || !result.usage.inputUnreported() {
		t.Errorf("usage = %+v", result.usage)
	}
}

func TestStreamSSEForwardsWithoutFlusher(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	clock := newStepClockAt(base, time.Millisecond)
	started := clock.Now()
	recorder := httptest.NewRecorder()
	writer := &plainWriter{recorder: recorder}
	payload := "data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":1}}\n\n"

	result, err := streamSSE(writer, strings.NewReader(payload), started, clock.Now)
	if err != nil {
		t.Fatalf("streamSSE() error = %v", err)
	}
	if recorder.Body.String() != payload {
		t.Errorf("body = %q, want %q", recorder.Body.String(), payload)
	}
	if result.usage.outputTokens != 1 || result.usage.outputUnreported() || !result.usage.inputUnreported() {
		t.Errorf("usage = %+v", result.usage)
	}
}
