package llmengine

import (
	"context"
	"sync"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

const eventBufferSize = 64

// eventHub fans out content-free attempt events to active subscribers.
type eventHub struct {
	mu          sync.Mutex
	subscribers map[chan llmdomain.RequestEvent]struct{}
}

func newEventHub() *eventHub {
	return &eventHub{subscribers: make(map[chan llmdomain.RequestEvent]struct{})}
}

func (h *eventHub) subscribe(ctx context.Context) <-chan llmdomain.RequestEvent {
	ch := make(chan llmdomain.RequestEvent, eventBufferSize)
	h.mu.Lock()
	h.subscribers[ch] = struct{}{}
	h.mu.Unlock()
	go h.closeOnDone(ctx, ch)
	return ch
}

func (h *eventHub) closeOnDone(ctx context.Context, ch chan llmdomain.RequestEvent) {
	<-ctx.Done()
	h.mu.Lock()
	delete(h.subscribers, ch)
	close(ch)
	h.mu.Unlock()
}

// publish sends ev to every subscriber without blocking. Subscribers with a
// full buffer drop the event.
func (h *eventHub) publish(ev llmdomain.RequestEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subscribers {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (h *eventHub) subscriberCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subscribers)
}

// SubscribeEvents returns a stream of content-free attempt events for the
// lifetime of ctx. The channel closes when ctx is done.
func (e *Engine) SubscribeEvents(ctx context.Context) (<-chan llmdomain.RequestEvent, error) {
	return e.events.subscribe(ctx), nil
}
