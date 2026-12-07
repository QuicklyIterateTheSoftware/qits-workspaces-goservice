// Package events is the service's three server-sent event streams
// (qits-3347): the hints of one workspace (/workspaces/{id}/events), the
// hints for every workspace (/events), and the frames of one technical
// process (/technical-processes/{id}/events). It is the Java
// WorkspaceEventBroadcaster, WorkspaceEventsController,
// GlobalEventsController and TechnicalProcessEventsController.
//
// A hint carries no data: its topic tells the browser what to read again.
// Hints are debounced per channel and topic (the first at once, then at most
// one more per window). A browser that reads too slowly is dropped: its
// buffer is small and bounded, and EventSource reconnects and reads
// everything again, so nothing is lost that a reconnect does not bring back.
package events

import (
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Topic is a hint's name on the wire (Java WorkspaceChangeHint.Topic, lower
// case with hyphens).
type Topic string

// The topics.
const (
	Telemetry         Topic = "telemetry"
	Commands          Topic = "commands"
	Files             Topic = "files"
	GitStatus         Topic = "git-status"
	AgentActivity     Topic = "agent-activity"
	Process           Topic = "process"
	PromptDraft       Topic = "prompt-draft"
	PromptAttachments Topic = "prompt-attachments"
	Agents            Topic = "agents"
)

var topics = map[string]Topic{}

func init() {
	for _, t := range []Topic{Telemetry, Commands, Files, GitStatus, AgentActivity, Process, PromptDraft,
		PromptAttachments, Agents} {
		topics[strings.ToUpper(strings.ReplaceAll(string(t), "-", "_"))] = t
	}
}

// TopicOf is the topic a daemon names in its enum spelling (AGENT_ACTIVITY),
// false for one this service does not know.
func TopicOf(name string) (Topic, bool) {
	t, ok := topics[name]
	return t, ok
}

// ping is the heartbeat's hint.
const ping = "ping"

// Defaults, as in Java.
const (
	DefaultDebounce  = time.Second
	DefaultHeartbeat = 25 * time.Second
	// DefaultBuffer is how many hints wait for one slow browser before it is
	// dropped.
	DefaultBuffer = 32
	// DefaultWriteTimeout bounds one write to a browser.
	DefaultWriteTimeout = 15 * time.Second
	// DefaultMaxStreams bounds the open streams of the whole service.
	DefaultMaxStreams = 1024
)

// Hub routes hints to the subscribed browsers. Its zero value is not usable:
// call NewHub.
type Hub struct {
	Debounce     time.Duration
	Heartbeat    time.Duration
	Buffer       int
	WriteTimeout time.Duration
	MaxStreams   int64

	open atomic.Int64

	mu       sync.Mutex
	channels map[string]map[*subscriber]struct{}
	windows  map[windowKey]*window
}

// NewHub is a hub with the defaults.
func NewHub() *Hub {
	return &Hub{Debounce: DefaultDebounce, Heartbeat: DefaultHeartbeat, Buffer: DefaultBuffer,
		WriteTimeout: DefaultWriteTimeout, MaxStreams: DefaultMaxStreams,
		channels: map[string]map[*subscriber]struct{}{}, windows: map[windowKey]*window{}}
}

// --- what producers call -------------------------------------------------------------------

// Fire announces a change (Java WorkspaceChangePublisher.fire). rowID names
// the workspace channel; with no row and no repository it is the global
// channel. A repository's own channel has no stream here, as in Java, so a
// hint for it alone reaches nobody.
func (h *Hub) Fire(repositoryID string, rowID int64, t Topic) {
	key, ok := channelKey(repositoryID, rowID)
	if !ok {
		return
	}
	h.hint(key, t)
}

// RuntimeChanged is a workspace's runtime status moving (Java
// runtimeChanged): git-status on its channel. The lifecycle's OnChange.
func (h *Hub) RuntimeChanged(repositoryID string, rowID int64) {
	h.Fire(repositoryID, rowID, GitStatus)
	h.Fire(repositoryID, 0, GitStatus)
}

// AgentsChanged is an agent placed, started, pushing a branch or changing
// state (Java Topic.AGENTS) on its workspace's channel. For qits-3344.
func (h *Hub) AgentsChanged(repositoryID string, rowID int64) {
	h.Fire(repositoryID, rowID, Agents)
}

// AgentActivityChanged is a workspace's agent activity rollup flipping (Java
// fireActivityFlip): on the workspace's channel and the global one. For
// qits-3344.
func (h *Hub) AgentActivityChanged(repositoryID string, rowID int64) {
	h.Fire(repositoryID, rowID, AgentActivity)
	h.Fire(repositoryID, 0, AgentActivity)
	h.Fire("", 0, AgentActivity)
}

// ProcessChanged is a technical process of the row beginning or ending.
// lifecycle.Processes' OnChange.
func (h *Hub) ProcessChanged(rowID int64) { h.Fire("", rowID, Process) }

// channelKey is a scope's channel: "w:<row>", "r:<repo>" or "g". Only the
// workspace and the global channel have streams.
func channelKey(repositoryID string, rowID int64) (string, bool) {
	switch {
	case rowID > 0:
		return "w:" + strconv.FormatInt(rowID, 10), true
	case repositoryID == "":
		return "g", true
	}
	return "", false
}

// --- the debounce -------------------------------------------------------------------------

type windowKey struct {
	channel string
	topic   Topic
}

type window struct{ trailing bool }

// hint emits at once when no window is open for the channel and topic, and
// opens one; a hint inside an open window is sent once when it closes.
func (h *Hub) hint(key string, t Topic) {
	k := windowKey{key, t}
	h.mu.Lock()
	if w, ok := h.windows[k]; ok {
		w.trailing = true
		h.mu.Unlock()
		return
	}
	h.windows[k] = &window{}
	h.mu.Unlock()
	time.AfterFunc(h.Debounce, func() { h.closeWindow(k) })
	h.emit(key, string(t))
}

func (h *Hub) closeWindow(k windowKey) {
	h.mu.Lock()
	w, ok := h.windows[k]
	if !ok || !w.trailing {
		delete(h.windows, k)
		h.mu.Unlock()
		return
	}
	w.trailing = false
	h.mu.Unlock()
	time.AfterFunc(h.Debounce, func() { h.closeWindow(k) })
	h.emit(k.channel, string(k.topic))
}

// --- subscribers --------------------------------------------------------------------------

type subscriber struct {
	hints   chan string
	dropped chan struct{}
	once    sync.Once
}

func (s *subscriber) drop() { s.once.Do(func() { close(s.dropped) }) }

// emit hands a hint to every subscriber of the channel. One whose buffer is
// full is dropped, never waited for.
func (h *Hub) emit(key, hint string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.channels[key] {
		select {
		case s.hints <- hint:
		default:
			s.drop()
			delete(h.channels[key], s)
		}
	}
	if len(h.channels[key]) == 0 {
		delete(h.channels, key)
	}
}

func (h *Hub) subscribe(key string) *subscriber {
	s := &subscriber{hints: make(chan string, max(h.Buffer, 1)), dropped: make(chan struct{})}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.channels[key] == nil {
		h.channels[key] = map[*subscriber]struct{}{}
	}
	h.channels[key][s] = struct{}{}
	return s
}

func (h *Hub) unsubscribe(key string, s *subscriber) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.channels[key], s)
	if len(h.channels[key]) == 0 {
		delete(h.channels, key)
	}
}

// OpenChannels is how many channels have a subscriber.
func (h *Hub) OpenChannels() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.channels)
}

// OpenStreams is how many streams are open.
func (h *Hub) OpenStreams() int64 { return h.open.Load() }

// admit counts a new stream, false when the service holds MaxStreams.
func (h *Hub) admit() bool {
	if h.open.Add(1) > h.MaxStreams {
		h.open.Add(-1)
		return false
	}
	return true
}

func (h *Hub) release() { h.open.Add(-1) }
