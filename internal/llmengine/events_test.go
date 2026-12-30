package llmengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

func receiveEvent(t *testing.T, ch <-chan llmdomain.RequestEvent, label string) llmdomain.RequestEvent {
	t.Helper()
	select {
	case ev := <-ch:
		return ev
	default:
		t.Fatalf("%s: no event received", label)
		return llmdomain.RequestEvent{}
	}
}

func assertNoEvent(t *testing.T, ch <-chan llmdomain.RequestEvent, label string) {
	t.Helper()
	select {
	case ev := <-ch:
		t.Fatalf("%s: unexpected extra event %+v", label, ev)
	default:
	}
}

func closeSubscription(cancel context.CancelFunc, ch <-chan llmdomain.RequestEvent) {
	cancel()
	for range ch {
	}
}

func TestEventsPublishedPerAttempt(t *testing.T) {
	t.Parallel()

	t.Run("streaming success", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil)
		ctx, cancel := context.WithCancel(t.Context())
		ch, err := h.engine.SubscribeEvents(ctx)
		if err != nil {
			t.Fatalf("SubscribeEvents() error = %v", err)
		}
		body := `{"model":"hf/Smart","messages":[{"role":"user","content":"super-secret-prompt"}]}`
		recorder := doRequest(h.handler, http.MethodPost, "/z/work/v1/messages", body, map[string]string{
			"X-Request-Id": "req-stream",
		})
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
		}
		entry := h.logs.onlyEntry(t)
		ev := receiveEvent(t, ch, "streaming success")
		want := llmdomain.RequestEventFromLog(entry)
		if !reflect.DeepEqual(ev, want) {
			t.Errorf("event = %+v, want %+v", ev, want)
		}
		if ev.RequestID != "req-stream" || ev.StatusCode != http.StatusOK || ev.Provider != "hf" || ev.Model != "Smart" {
			t.Errorf("event fields = %+v", ev)
		}
		encoded, err := json.Marshal(ev)
		if err != nil {
			t.Fatalf("json.Marshal(event) error = %v", err)
		}
		if strings.Contains(string(encoded), "super-secret-prompt") {
			t.Errorf("event leaked prompt content: %s", encoded)
		}
		assertNoEvent(t, ch, "streaming success")
		closeSubscription(cancel, ch)
	})

	t.Run("non-streaming success", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil)
		h.provider.respond = respondOK()
		ctx, cancel := context.WithCancel(t.Context())
		ch, err := h.engine.SubscribeEvents(ctx)
		if err != nil {
			t.Fatalf("SubscribeEvents() error = %v", err)
		}
		recorder := doRequest(h.handler, http.MethodPost, "/z/work/v1/messages", `{"model":"hf/Smart"}`, map[string]string{
			"X-Request-Id": "req-buffered",
		})
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
		}
		entry := h.logs.onlyEntry(t)
		ev := receiveEvent(t, ch, "non-streaming success")
		if want := llmdomain.RequestEventFromLog(entry); !reflect.DeepEqual(ev, want) {
			t.Errorf("event = %+v, want %+v", ev, want)
		}
		if ev.RequestID != "req-buffered" || ev.InputTokens != 3 || ev.OutputTokens != 2 {
			t.Errorf("event fields = %+v", ev)
		}
		assertNoEvent(t, ch, "non-streaming success")
		closeSubscription(cancel, ch)
	})

	t.Run("failure", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil)
		h.provider.respond = respondFailure(http.StatusTooManyRequests, llmdomain.FailureRateLimit, 0,
			`{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`)
		ctx, cancel := context.WithCancel(t.Context())
		ch, err := h.engine.SubscribeEvents(ctx)
		if err != nil {
			t.Fatalf("SubscribeEvents() error = %v", err)
		}
		recorder := doRequest(h.handler, http.MethodPost, "/z/work/v1/messages", `{"model":"hf/Smart"}`, map[string]string{
			"X-Request-Id": "req-failure",
		})
		if recorder.Code != http.StatusTooManyRequests {
			t.Fatalf("status = %d, want 429 (body %s)", recorder.Code, recorder.Body.String())
		}
		entry := h.logs.onlyEntry(t)
		ev := receiveEvent(t, ch, "failure")
		if want := llmdomain.RequestEventFromLog(entry); !reflect.DeepEqual(ev, want) {
			t.Errorf("event = %+v, want %+v", ev, want)
		}
		if ev.StatusCode != http.StatusTooManyRequests || ev.FailureClass != llmdomain.FailureRateLimit {
			t.Errorf("event status/class = %d %q, want 429 rate_limit", ev.StatusCode, ev.FailureClass)
		}
		assertNoEvent(t, ch, "failure")
		closeSubscription(cancel, ch)
	})

	t.Run("insert error still publishes", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil)
		h.logs.setInsertErr(errors.New("disk full"))
		ctx, cancel := context.WithCancel(t.Context())
		ch, err := h.engine.SubscribeEvents(ctx)
		if err != nil {
			t.Fatalf("SubscribeEvents() error = %v", err)
		}
		recorder := doRequest(h.handler, http.MethodPost, "/z/work/v1/messages", `{"model":"hf/Smart"}`, map[string]string{
			"X-Request-Id": "req-log-fail",
		})
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
		}
		if entries := h.logs.entriesCopy(); len(entries) != 0 {
			t.Errorf("log entries = %d, want 0", len(entries))
		}
		if got := h.logs.LogWriteFailures(); got != 1 {
			t.Errorf("LogWriteFailures() = %d, want 1", got)
		}
		ev := receiveEvent(t, ch, "insert error")
		if ev.RequestID != "req-log-fail" || ev.StatusCode != http.StatusOK || ev.Provider != "hf" ||
			ev.Model != "Smart" || ev.Zone != "work" {
			t.Errorf("event = %+v", ev)
		}
		assertNoEvent(t, ch, "insert error")
		closeSubscription(cancel, ch)
	})

	t.Run("each attempt in fallback chain publishes", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, func(cfg *Config) {
			cfg.Aliases = workAlias(
				Target{ProviderID: "hf", Model: "Smart"},
				Target{ProviderID: "hf", Model: "Fast"},
			)
		})
		h.provider.respond = respondSequence(
			respondFailure(http.StatusTooManyRequests, llmdomain.FailureRateLimit, 0,
				`{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`),
			respondOK(),
		)
		ctx, cancel := context.WithCancel(t.Context())
		ch, err := h.engine.SubscribeEvents(ctx)
		if err != nil {
			t.Fatalf("SubscribeEvents() error = %v", err)
		}
		recorder := doRequest(h.handler, http.MethodPost, "/z/work/v1/messages", `{"model":"smart"}`, map[string]string{
			"X-Request-Id": "req-fallback",
		})
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
		}
		entries := h.logs.entriesCopy()
		if len(entries) != 2 {
			t.Fatalf("log entries = %d, want 2", len(entries))
		}
		first := receiveEvent(t, ch, "fallback attempt 0")
		if want := llmdomain.RequestEventFromLog(entries[0]); !reflect.DeepEqual(first, want) {
			t.Errorf("first event = %+v, want %+v", first, want)
		}
		if first.AttemptIndex != 0 || first.Provider != "hf" || first.Model != "Smart" || first.StatusCode != http.StatusTooManyRequests {
			t.Errorf("first event fields = %+v", first)
		}
		second := receiveEvent(t, ch, "fallback attempt 1")
		if want := llmdomain.RequestEventFromLog(entries[1]); !reflect.DeepEqual(second, want) {
			t.Errorf("second event = %+v, want %+v", second, want)
		}
		if second.AttemptIndex != 1 || second.Model != "Fast" || second.FallbackFrom != "hf/Smart" || second.StatusCode != http.StatusOK {
			t.Errorf("second event fields = %+v", second)
		}
		assertNoEvent(t, ch, "fallback chain")
		closeSubscription(cancel, ch)
	})
}

func TestSlowSubscriberDropsWithoutBlocking(t *testing.T) {
	t.Parallel()

	hub := newEventHub()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	slow := hub.subscribe(ctx)

	for i := range eventBufferSize {
		hub.publish(llmdomain.RequestEvent{RequestID: fmt.Sprintf("ev-%d", i)})
	}
	for i := range 8 {
		hub.publish(llmdomain.RequestEvent{RequestID: fmt.Sprintf("dropped-%d", i)})
	}
	fresh := hub.subscribe(ctx)
	hub.publish(llmdomain.RequestEvent{RequestID: "after-full"})

	if got := len(slow); got != eventBufferSize {
		t.Fatalf("slow subscriber buffered = %d, want %d", got, eventBufferSize)
	}
	select {
	case ev := <-fresh:
		if ev.RequestID != "after-full" {
			t.Errorf("fresh subscriber event = %+v, want after-full", ev)
		}
	default:
		t.Fatal("fresh subscriber received no event")
	}
	if first := <-slow; first.RequestID != "ev-0" {
		t.Errorf("slow subscriber first event = %q, want ev-0", first.RequestID)
	}
	if got := hub.subscriberCount(); got != 2 {
		t.Errorf("subscriberCount = %d, want 2", got)
	}

	cancel()
	drained := 0
	for range slow {
		drained++
	}
	if drained != eventBufferSize-1 {
		t.Errorf("slow subscriber drained = %d, want %d", drained, eventBufferSize-1)
	}
	for range fresh {
	}
	if got := hub.subscriberCount(); got != 0 {
		t.Errorf("subscriberCount after cancel = %d, want 0", got)
	}
}

func TestSubscribeCancelClosesChannelAndUnsubscribes(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	ctx, cancel := context.WithCancel(t.Context())
	ch, err := h.engine.SubscribeEvents(ctx)
	if err != nil {
		t.Fatalf("SubscribeEvents() error = %v", err)
	}
	if cap(ch) != eventBufferSize {
		t.Errorf("SubscribeEvents() capacity = %d, want %d", cap(ch), eventBufferSize)
	}
	if got := h.engine.events.subscriberCount(); got != 1 {
		t.Fatalf("subscriberCount = %d, want 1", got)
	}

	h.engine.events.publish(llmdomain.RequestEvent{RequestID: "req-1", Provider: "hf", Model: "Smart"})
	select {
	case got := <-ch:
		if got.RequestID != "req-1" {
			t.Errorf("event = %+v, want req-1", got)
		}
	default:
		t.Fatal("subscriber received no event")
	}

	cancel()
	if _, ok := <-ch; ok {
		t.Fatal("channel still open after cancel, want closed")
	}
	if got := h.engine.events.subscriberCount(); got != 0 {
		t.Errorf("subscriberCount after cancel = %d, want 0", got)
	}

	ctx2, cancel2 := context.WithCancel(t.Context())
	ch2, err := h.engine.SubscribeEvents(ctx2)
	if err != nil {
		t.Fatalf("SubscribeEvents(second) error = %v", err)
	}
	h.engine.events.publish(llmdomain.RequestEvent{RequestID: "req-2"})
	select {
	case got := <-ch2:
		if got.RequestID != "req-2" {
			t.Errorf("second subscriber event = %+v, want req-2", got)
		}
	default:
		t.Fatal("second subscriber received no event")
	}
	cancel2()
	if _, ok := <-ch2; ok {
		t.Fatal("second channel still open after cancel, want closed")
	}

	canceledCtx, cancelImmediately := context.WithCancel(t.Context())
	cancelImmediately()
	ch3, err := h.engine.SubscribeEvents(canceledCtx)
	if err != nil {
		t.Fatalf("SubscribeEvents(canceled) error = %v", err)
	}
	if _, ok := <-ch3; ok {
		t.Fatal("channel for canceled context remained open")
	}
	if got := h.engine.events.subscriberCount(); got != 0 {
		t.Errorf("subscriberCount after canceled subscription = %d, want 0", got)
	}
}

func TestConcurrentPublishCancelRace(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	const (
		publishers         = 8
		eventsPerPublisher = 200
		subscribers        = 8
		resubscribes       = 20
	)
	baseCtx := t.Context()
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range publishers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for i := range eventsPerPublisher {
				h.engine.events.publish(llmdomain.RequestEvent{RequestID: fmt.Sprintf("req-%d", i)})
			}
		}()
	}
	for range subscribers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for range resubscribes {
				ctx, cancel := context.WithCancel(baseCtx)
				ch, err := h.engine.SubscribeEvents(ctx)
				if err != nil {
					t.Errorf("SubscribeEvents() error = %v", err)
					cancel()
					return
				}
				select {
				case <-ch:
				default:
				}
				cancel()
				for range ch {
				}
			}
		}()
	}
	close(start)
	wg.Wait()

	if got := h.engine.events.subscriberCount(); got != 0 {
		t.Fatalf("subscriberCount after concurrent race = %d, want 0", got)
	}
}
