package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"
)

type sseFrame struct {
	event string
	data  []byte
}

var resyncFrame = sseFrame{
	event: "resync",
	data:  []byte(`{}`),
}

type EventBus struct {
	mu          sync.RWMutex
	subscribers map[chan sseFrame]struct{}
}

func newEventBus() *EventBus {
	return &EventBus{
		subscribers: make(map[chan sseFrame]struct{}),
	}
}

func (b *EventBus) Subscribe() (chan sseFrame, func()) {
	ch := make(chan sseFrame, 256)
	b.mu.Lock()
	b.subscribers[ch] = struct{}{}
	b.mu.Unlock()
	return ch, func() {
		b.mu.Lock()
		if _, ok := b.subscribers[ch]; ok {
			delete(b.subscribers, ch)
			close(ch)
		}
		b.mu.Unlock()
	}
}

func (b *EventBus) Publish(event string, payload any) {
	if b == nil {
		return
	}
	b.mu.RLock()
	if len(b.subscribers) == 0 {
		b.mu.RUnlock()
		return
	}
	data, err := json.Marshal(payload)
	if err != nil {
		b.mu.RUnlock()
		return
	}
	frame := sseFrame{event: event, data: data}
	for ch := range b.subscribers {
		select {
		case ch <- frame:
		default:
			// Buffer overflow: drain stale frames and signal client to resync cleanly
			for {
				select {
				case <-ch:
				default:
					goto drained
				}
			}
		drained:
			select {
			case ch <- resyncFrame:
			default:
			}
		}
	}
	b.mu.RUnlock()
}

func (b *EventBus) SubscriberCount() int {
	if b == nil {
		return 0
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.subscribers)
}

func handleEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	bus := eventBus
	if bus == nil {
		http.Error(w, "events unavailable", http.StatusServiceUnavailable)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch, unsubscribe := bus.Subscribe()
	defer unsubscribe()

	// Send an initial comment so the browser resolves EventSource onopen immediately
	_, _ = fmt.Fprint(w, ": connected\n\n")
	flusher.Flush()

	keepalive := time.NewTicker(30 * time.Second)
	defer keepalive.Stop()

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case frame, open := <-ch:
			if !open {
				return
			}
			if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", frame.event, frame.data); err != nil {
				return
			}
			flusher.Flush()
		case <-keepalive.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}
