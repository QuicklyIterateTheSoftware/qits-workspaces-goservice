package events

import (
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
)

// --- the hub (Java WorkspaceEventBroadcasterTest) ---

func testHub() *Hub {
	h := NewHub()
	h.Debounce = 150 * time.Millisecond
	h.Heartbeat = time.Hour
	return h
}

// next is the next hint within a second, or "" when none comes.
func next(s *subscriber) string {
	select {
	case h := <-s.hints:
		return h
	case <-time.After(time.Second):
		return ""
	}
}

// quiet tells whether no hint comes for a while.
func quiet(s *subscriber, d time.Duration) bool {
	select {
	case <-s.hints:
		return false
	case <-time.After(d):
		return true
	}
}

func TestDeliversTheHyphenatedTopicNameToTheWorkspaceChannel(t *testing.T) {
	h := testHub()
	s := h.subscribe("w:42")
	h.Fire("r1", 42, GitStatus)
	if got := next(s); got != "git-status" {
		t.Fatalf("%q", got)
	}
	if topic, ok := TopicOf("AGENT_ACTIVITY"); !ok || topic != AgentActivity {
		t.Fatalf("%q %v", topic, ok)
	}
	if _, ok := TopicOf("SOMETHING_NEW"); ok {
		t.Fatal("an unknown topic is known")
	}
}

func TestAHintForOneWorkspaceDoesNotReachAnother(t *testing.T) {
	h := testHub()
	one, two := h.subscribe("w:1"), h.subscribe("w:2")
	h.Fire("r1", 1, Files)
	if next(one) != "files" || !quiet(two, 200*time.Millisecond) {
		t.Fatal("the hint went to the wrong workspace")
	}
}

func TestTheGlobalChannelIsIsolatedFromWorkspaceAndRepositoryChannels(t *testing.T) {
	h := testHub()
	global, ws := h.subscribe("g"), h.subscribe("w:1")
	h.Fire("r1", 1, Commands)
	h.Fire("r1", 0, Commands)
	if !quiet(global, 200*time.Millisecond) {
		t.Fatal("a workspace or repository hint reached the global channel")
	}
	if next(ws) != "commands" {
		t.Fatal("the workspace missed its hint")
	}
	h.Fire("", 0, Agents)
	if next(global) != "agents" || !quiet(ws, 200*time.Millisecond) {
		t.Fatal("a global hint went astray")
	}
}

func TestDebounceCollapsesABurstToAtMostLeadingPlusTrailing(t *testing.T) {
	h := testHub()
	s := h.subscribe("w:7")
	for range 20 {
		h.Fire("r1", 7, Telemetry)
	}
	got := 0
	for {
		select {
		case <-s.hints:
			got++
			continue
		case <-time.After(500 * time.Millisecond):
		}
		break
	}
	if got != 2 {
		t.Fatalf("%d hints for a burst, want the leading and one trailing", got)
	}
	// A single hint after the window closed is leading again, at once.
	h.Fire("r1", 7, Telemetry)
	if next(s) != "telemetry" || !quiet(s, 300*time.Millisecond) {
		t.Fatal("a lone hint is not exactly one")
	}
}

func TestDistinctTopicsForTheSameWorkspaceEachEmitTheirLeadingHint(t *testing.T) {
	h := testHub()
	s := h.subscribe("w:7")
	h.Fire("r1", 7, Files)
	h.Fire("r1", 7, Commands)
	if a, b := next(s), next(s); a != "files" || b != "commands" {
		t.Fatalf("%q %q", a, b)
	}
}

func TestTheChannelIsDroppedWhenItsLastSubscriberCancels(t *testing.T) {
	h := testHub()
	a, b := h.subscribe("w:3"), h.subscribe("w:3")
	h.unsubscribe("w:3", a)
	if h.OpenChannels() != 1 {
		t.Fatal("the channel went with its first subscriber")
	}
	h.unsubscribe("w:3", b)
	if h.OpenChannels() != 0 {
		t.Fatal("the channel outlived its subscribers")
	}
}

func TestHintsForAWorkspaceWithNoSubscribersAreSafelyDropped(t *testing.T) {
	h := testHub()
	h.Fire("r1", 99, Process)
	h.RuntimeChanged("r1", 99)
	h.AgentActivityChanged("r1", 99)
	h.Fire("", -1, Process)
	if h.OpenChannels() != 0 {
		t.Fatal("a hint opened a channel")
	}
}

// A subscriber that does not read is dropped once its buffer is full, and
// the others still get every hint.
func TestASlowSubscriberIsDroppedAndTheOthersStillHear(t *testing.T) {
	h := testHub()
	h.Buffer = 2
	slow, fast := h.subscribe("w:5"), h.subscribe("w:5")
	for _, topic := range []Topic{Files, Commands, Telemetry, Agents} {
		h.Fire("r1", 5, topic)
		if next(fast) != string(topic) {
			t.Fatalf("the reading subscriber missed %s", topic)
		}
	}
	select {
	case <-slow.dropped:
	case <-time.After(time.Second):
		t.Fatal("the slow subscriber was kept")
	}
	if len(slow.hints) != 2 {
		t.Fatalf("the slow subscriber holds %d hints", len(slow.hints))
	}
	h.unsubscribe("w:5", fast)
	if h.OpenChannels() != 0 {
		t.Fatal("the dropped subscriber is still subscribed")
	}
}

// The producers' helpers name the channels Java fires on.
func TestTheProducersHelpersFireOnTheirChannels(t *testing.T) {
	h := testHub()
	ws, global := h.subscribe("w:4"), h.subscribe("g")
	h.RuntimeChanged("r1", 4)
	h.ProcessChanged(4)
	h.AgentsChanged("r1", 4)
	h.AgentActivityChanged("r1", 4)
	var got []string
	for range 4 {
		got = append(got, next(ws))
	}
	if strings.Join(got, ",") != "git-status,process,agents,agent-activity" {
		t.Fatalf("workspace: %v", got)
	}
	if next(global) != "agent-activity" || !quiet(global, 200*time.Millisecond) {
		t.Fatal("global: not exactly the activity flip")
	}
}

// A daemon's WorkspaceChanged nudge becomes its hint; anything else is ignored.
func TestADaemonsNudgeBecomesItsHint(t *testing.T) {
	h := testHub()
	s := h.subscribe("w:8")
	l := DaemonListener{Hub: h}
	topic := "PROMPT_DRAFT"
	unknown := "SOMETHING_NEW"
	l.DaemonFrame(8, daemonproto.WorkspaceChanged{Topic: &unknown})
	for _, memory := range []string{"memory", "MEMORY"} { // the project memory's own (qits-5408), no browser's
		l.DaemonFrame(8, daemonproto.WorkspaceChanged{Topic: &memory})
	}
	l.DaemonFrame(8, daemonproto.WorkspaceChanged{})
	l.DaemonFrame(8, daemonproto.WorkspaceChanged{Topic: &topic})
	if got := next(s); got != "prompt-draft" || !quiet(s, 200*time.Millisecond) {
		t.Fatalf("%q", got)
	}
}
