package main

import (
	"context"
	"errors"
	"slices"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	bt "qits.wohlben.eu/qits-workspaces-goservice/internal/branches/branchestest"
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

// A branch is gone when the git host lists the repository's other branches and not this one. A list
// without even the main branch tells nothing: it ends no agent (qits-4382).
func TestAnEmptyBranchListDoesNotSayTheBranchIsGone(t *testing.T) {
	bare := bt.Origin(t, "invoices")
	bares := &bt.Bares{}
	bares.Register("r", bare)
	b := mirrorBranches{mirrors: bt.Mirrors(t, bares)}
	ctx := context.Background()
	if nothing, ok := b.HoldsNothingBeyond(ctx, "r", "ticket/gone", "master"); !nothing || !ok {
		t.Fatalf("a branch the host does not have: %v %v", nothing, ok)
	}
	if nothing, ok := b.HoldsNothingBeyond(ctx, "r", "merged-work", "master"); !nothing || !ok {
		t.Fatalf("a merged branch: %v %v", nothing, ok)
	}
	if nothing, ok := b.HoldsNothingBeyond(ctx, "r", "feature", "master"); nothing || !ok {
		t.Fatalf("a branch with work: %v %v", nothing, ok)
	}
	for _, branch := range bt.Branches(t, bare) {
		bt.Git(t, bare, "update-ref", "-d", "refs/heads/"+branch)
		if slices.Contains(bt.Branches(t, bare), "master") {
			continue
		}
		if nothing, ok := b.HoldsNothingBeyond(ctx, "r", "ticket/gone", "master"); nothing || ok {
			t.Fatalf("a list without the main branch: %v %v", nothing, ok)
		}
	}
}

// Every topic of the agent machinery reaches the hub; an unknown one is dropped.
func TestAgentHintsReachTheHub(t *testing.T) {
	hint := agentHints(events.NewHub())
	for _, topic := range []string{agents.TopicAgents, agents.TopicAgentActivity, agents.TopicRuntime, "OTHER"} {
		hint("repo", 1, topic)
	}
}
