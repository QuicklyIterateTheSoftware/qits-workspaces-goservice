package agents

import "testing"

func TestCountedSessionName(t *testing.T) {
	item := func(id, status string) WorkItem {
		return WorkItem{ID: "id-" + id, QualifiedID: id, Status: status, Title: "Fix  the\nlogin"}
	}
	for name, c := range map[string]struct {
		agent string
		items []WorkItem
		want  string
	}{
		"no work":           {"fox", nil, "fox"},
		"one open":          {"fox", []WorkItem{item("qits-1", "READY")}, "0/1 fox"},
		"one left open":     {"Ad hoc 4", []WorkItem{item("qits-1", "DONE"), item("qits-2", "IMPLEMENTING")}, "1/2 Ad hoc 4"},
		"several open":      {"fox", []WorkItem{item("qits-1", "verified "), item("qits-2", "READY"), item("qits-3", "READY")}, "1/3 fox"},
		"every done status": {"fox", []WorkItem{item("1", "VERIFIED"), item("2", "DONE"), item("3", "DROPPED"), item("4", "RESOLVED"), item("5", "OBSOLETE"), item("6", "NEW"), item("7", "NEW")}, "5/7 fox"},
		"all done, one":     {"Ad hoc 1", []WorkItem{item("qits-1", "DONE")}, "1/1 Ad hoc 1"},
		"all done, several": {"fox", []WorkItem{item("qits-1", "DONE"), item("qits-2", "VERIFIED")}, "2/2 fox"},
	} {
		if got := counted(c.items, c.agent); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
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
