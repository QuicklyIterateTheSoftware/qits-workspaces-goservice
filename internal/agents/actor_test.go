package agents

import "testing"

// An agent never reads an id in place of a name (qits-5035).
func TestWhoDidIt(t *testing.T) {
	const id = "ab9c11c9-c970-4068-9016-fdba1978eb04"
	for _, c := range []struct{ name, principal, want string }{
		{"Alice", id, "Alice"},
		{" ", "alice", "alice"},
		{"", id, ""},
		{id, "alice", "alice"},
		{"", "tok-workspace-agent-" + id, ""},
		{"", "", ""},
	} {
		if got := standingActor(&c.name, &c.principal); got != c.want {
			t.Errorf("%q, %q: %q, not %q", c.name, c.principal, got, c.want)
		}
	}
	if got := standingActor(nil, nil); got != "" {
		t.Error(got)
	}
	if got := commentWho(EntityCommentedEvent{Author: id}); got != "Somebody" {
		t.Error(got)
	}
	if got := commentWho(EntityCommentedEvent{Author: "bob"}); got != "bob" {
		t.Error(got)
	}
	of := "alice"
	if got := commentWho(EntityCommentedEvent{Author: id, AuthorAgentOf: &of}); got != "alice's agent" {
		t.Error(got)
	}
	of = id
	if got := commentWho(EntityCommentedEvent{Author: id, AuthorAgentOf: &of}); got != "Somebody's agent" {
		t.Error(got)
	}
}
