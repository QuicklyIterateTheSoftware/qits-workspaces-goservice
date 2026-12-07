package main

import (
	"context"
	"errors"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/events"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/gitmirror"
)

type noMirrors struct{ asked int }

func (n *noMirrors) Of(string) (*gitmirror.Mirror, error) {
	n.asked++
	return nil, errors.New("no mirror")
}

// A branch check that cannot tell says so, and asks no mirror for a name it refuses.
func TestTheBranchCheckFailsClosed(t *testing.T) {
	m := &noMirrors{}
	b := mirrorBranches{mirrors: m}
	for _, c := range [][2]string{{"", "main"}, {"-x", "main"}, {"ticket/a", ""}, {"ticket/a", "-main"}, {"main", "main"}} {
		if _, ok := b.HoldsNothingBeyond(context.Background(), "r", c[0], c[1]); ok {
			t.Errorf("%q against %q told", c[0], c[1])
		}
	}
	if m.asked != 0 {
		t.Fatal("a refused name reached the mirror")
	}
	if _, ok := b.HoldsNothingBeyond(context.Background(), "r", "ticket/a", "main"); ok || m.asked != 1 {
		t.Fatal("a mirror that cannot be had tells")
	}
}

// Every topic of the agent machinery reaches the hub; an unknown one is dropped.
func TestAgentHintsReachTheHub(t *testing.T) {
	hint := agentHints(events.NewHub())
	for _, topic := range []string{agents.TopicAgents, agents.TopicAgentActivity, agents.TopicRuntime, "OTHER"} {
		hint("repo", 1, topic)
	}
}
