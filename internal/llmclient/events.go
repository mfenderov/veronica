package llmclient

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

const (
	eventChannelBuffer = 16
	maxEventLineBytes  = 1 << 20
)

// SubscribeEvents opens the control API SSE stream and returns a channel of
// content-free request events. The channel closes when the stream ends, the
// context is canceled, or a malformed event frame arrives.
func (c *Client) SubscribeEvents(ctx context.Context) (<-chan llmdomain.RequestEvent, error) {
	req, err := c.newRequest(ctx, http.MethodGet, "/control/v1/events", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := c.stream.Do(req)
	if err != nil {
		return nil, fmt.Errorf("control API: %w", err)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		payload, tooLarge, readErr := readCappedBody(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, fmt.Errorf("control API: read response: %w", readErr)
		}
		if tooLarge {
			return nil, errBodyTooLarge
		}
		return nil, statusError(resp.Status, payload)
	}
	events := make(chan llmdomain.RequestEvent, eventChannelBuffer)
	go streamEvents(ctx, resp.Body, events)
	return events, nil
}

func streamEvents(ctx context.Context, body io.ReadCloser, events chan<- llmdomain.RequestEvent) {
	defer close(events)
	defer body.Close()
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), maxEventLineBytes)
	var dataLines []string
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if !emitEvent(ctx, events, dataLines) {
				return
			}
			dataLines = nil
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if payload, ok := strings.CutPrefix(line, "data:"); ok {
			dataLines = append(dataLines, strings.TrimPrefix(payload, " "))
		}
	}
}

func emitEvent(ctx context.Context, events chan<- llmdomain.RequestEvent, dataLines []string) bool {
	if len(dataLines) == 0 {
		return true
	}
	var event llmdomain.RequestEvent
	if err := json.Unmarshal([]byte(strings.Join(dataLines, "\n")), &event); err != nil {
		return false
	}
	select {
	case events <- event:
		return true
	case <-ctx.Done():
		return false
	}
}
