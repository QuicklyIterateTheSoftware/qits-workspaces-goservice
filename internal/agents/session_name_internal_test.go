package agents

import (
	"strings"
	"testing"
)

func TestSessionNameSaysTheWork(t *testing.T) {
	item := func(id, status string) WorkItem {
		return WorkItem{ID: "id-" + id, QualifiedID: id, Status: status, Title: "Fix  the\nlogin"}
	}
	for name, c := range map[string]struct {
		items []WorkItem
		last  string
		want  string
	}{
		"no work":                            {nil, "", "fox"},
		"the last item was taken away":       {nil, "1/2 fox", "fox"},
		"one open":                           {[]WorkItem{item("qits-1", "READY")}, "", "0/1 qits-1 Fix the login"},
		"one left open":                      {[]WorkItem{item("qits-1", "DONE"), item("qits-2", "IMPLEMENTING")}, "0/2 fox", "1/2 qits-2 Fix the login"},
		"several open":                       {[]WorkItem{item("qits-1", "verified "), item("qits-2", "READY"), item("qits-3", "READY")}, "0/1 qits-1 x", "1/3 fox"},
		"every done status":                  {[]WorkItem{item("1", "VERIFIED"), item("2", "DONE"), item("3", "DROPPED"), item("4", "RESOLVED"), item("5", "OBSOLETE"), item("6", "NEW"), item("7", "NEW")}, "", "5/7 fox"},
		"all done keeps the item":            {[]WorkItem{item("qits-1", "DONE"), item("qits-2", "VERIFIED")}, "1/2 qits-2 Fix the login", "2/2 qits-2 Fix the login"},
		"all done, a name of the old form":   {[]WorkItem{item("qits-1", "DONE"), item("qits-2", "VERIFIED")}, "qits-2 Fix the login", "2/2 qits-2 Fix the login"},
		"all done at once":                   {[]WorkItem{item("qits-1", "DONE"), item("qits-2", "VERIFIED")}, "0/2 fox", "2/2 fox"},
		"all done, its item was taken away":  {[]WorkItem{item("qits-1", "DONE"), item("qits-2", "VERIFIED")}, "1/2 qits-12 Fix the login", "2/2 fox"},
		"all done, one item, name not known": {[]WorkItem{item("qits-1", "DONE")}, "", "1/1 qits-1 Fix the login"},
		"all done, two items, not known":     {[]WorkItem{item("qits-1", "DONE"), item("qits-2", "DROPPED")}, "", "2/2 fox"},
		"no title":                           {[]WorkItem{{ID: "x", QualifiedID: "qits-1"}}, "", "0/1 qits-1"},
		"never an item's inner id":           {[]WorkItem{{ID: "x"}}, "", "0/1 fox"},
	} {
		if got := sessionName("fox", c.items, c.last); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
	for in, want := range map[string]string{
		" a\t\r\n\x1b b\u2028c ": "a b c",
		strings.Repeat("ü", 120): strings.Repeat("ü", 120),
		strings.Repeat("ü", 121): strings.Repeat("ü", 119) + "…",
	} {
		if got := sessionTitle(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}

func TestAWorkersNameAlwaysHasTheCounter(t *testing.T) {
	var items []WorkItem
	if got := counted(items, "worker-5"); got != "worker-5" {
		t.Errorf("without work: %q", got)
	}
	for _, status := range []string{"VERIFIED", "DONE", "DROPPED", "RESOLVED", "OBSOLETE", "IMPLEMENTED"} {
		items = append(items, WorkItem{QualifiedID: "qits-1", Status: status, Title: "x"})
	}
	if got := counted(items, "worker-5"); got != "5/6 worker-5" {
		t.Errorf("%q", got)
	}
}
