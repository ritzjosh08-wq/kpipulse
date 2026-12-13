package api

import (
	"encoding/json"
	"sync"
	"sync/atomic"
)

// Message is one server-sent event: a sequential ID, a name and a JSON
// payload.
type Message struct {
	ID    uint64
	Event string
	Data  []byte
}

// Hub fans messages out to SSE subscribers and remembers the most recent
// ones for clients that reconnect with Last-Event-ID. Publish never
// blocks: a subscriber whose buffer is full misses the message, which is
// counted, so a slow browser cannot stall detection.
type Hub struct {
	mu      sync.Mutex
	subs    map[chan Message]struct{}
	dropped atomic.Uint64
	next    uint64
	ring    []Message
	pos     int // next slot to overwrite once the ring is full
}

// NewHub creates a hub that remembers the last replay messages.
func NewHub(replay int) *Hub {
	return &Hub{subs: map[chan Message]struct{}{}, ring: make([]Message, 0, max(replay, 1))}
}

// Subscribe returns a channel of messages and a function to unsubscribe.
func (h *Hub) Subscribe(buffer int) (<-chan Message, func()) {
	ch := make(chan Message, max(buffer, 1))
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			h.mu.Lock()
			delete(h.subs, ch)
			h.mu.Unlock()
		})
	}
}

// Publish assigns the next ID, remembers the message and sends it to every
// subscriber without blocking.
func (h *Hub) Publish(event string, data []byte) Message {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.next++
	msg := Message{ID: h.next, Event: event, Data: data}
	if len(h.ring) < cap(h.ring) {
		h.ring = append(h.ring, msg)
	} else {
		h.ring[h.pos] = msg
		h.pos = (h.pos + 1) % len(h.ring)
	}
	for ch := range h.subs {
		select {
		case ch <- msg:
		default:
			h.dropped.Add(1)
		}
	}
	return msg
}

// PublishJSON marshals v and publishes it. Marshal errors are returned and
// nothing is published.
func (h *Hub) PublishJSON(event string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	h.Publish(event, b)
	return nil
}

// Since returns remembered messages with ID > id, oldest first. complete is
// false when some messages after id were already forgotten, so the client
// should reload its state instead of relying on the replay.
func (h *Hub) Since(id uint64) (msgs []Message, complete bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.ring) == 0 || id >= h.next {
		return nil, id <= h.next
	}
	n := len(h.ring)
	for i := 0; i < n; i++ {
		if m := h.ring[(h.pos+i)%n]; m.ID > id {
			msgs = append(msgs, m)
		}
	}
	return msgs, msgs[0].ID == id+1
}

// LastID returns the ID of the most recent message (0 if none).
func (h *Hub) LastID() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.next
}

// Subscribers returns the number of active subscribers.
func (h *Hub) Subscribers() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

// Dropped returns how many messages slow subscribers missed.
func (h *Hub) Dropped() uint64 { return h.dropped.Load() }
