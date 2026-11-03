package agent

import "sync"

// Event is a message streamed to the UI.
type Event struct {
	Kind string // "log", "progress", or "state"
	Data string
}

// Hub broadcasts run events to subscribers and keeps a backlog of log lines
// so a reconnecting browser sees the current run.
type Hub struct {
	mu       sync.Mutex
	backlog  []string
	progress string
	steps    string
	subs     map[chan Event]struct{}
}

const backlogSize = 1000

func NewHub() *Hub { return &Hub{subs: map[chan Event]struct{}{}} }

// Reset clears the backlog at the start of a run.
func (h *Hub) Reset() {
	h.mu.Lock()
	h.backlog, h.progress, h.steps = nil, "", ""
	h.mu.Unlock()
}

// Publish sends e to all subscribers; slow subscribers miss events.
func (h *Hub) Publish(e Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch e.Kind {
	case "log":
		h.backlog = append(h.backlog, e.Data)
		if len(h.backlog) > backlogSize {
			h.backlog = h.backlog[len(h.backlog)-backlogSize:]
		}
	case "progress":
		h.progress = e.Data
	case "steps":
		h.steps = e.Data
	}
	for ch := range h.subs {
		select {
		case ch <- e:
		default:
		}
	}
}

// Subscribe returns the backlog as events and a channel for new events.
func (h *Hub) Subscribe() ([]Event, chan Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var initial []Event
	for _, l := range h.backlog {
		initial = append(initial, Event{Kind: "log", Data: l})
	}
	if h.progress != "" {
		initial = append(initial, Event{Kind: "progress", Data: h.progress})
	}
	if h.steps != "" {
		initial = append(initial, Event{Kind: "steps", Data: h.steps})
	}
	ch := make(chan Event, 256)
	h.subs[ch] = struct{}{}
	return initial, ch
}

func (h *Hub) Unsubscribe(ch chan Event) {
	h.mu.Lock()
	delete(h.subs, ch)
	h.mu.Unlock()
}

// Lines returns the backlog.
func (h *Hub) Lines() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string{}, h.backlog...)
}
