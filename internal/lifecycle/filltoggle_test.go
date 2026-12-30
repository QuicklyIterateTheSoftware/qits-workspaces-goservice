package lifecycle_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-integrations-golib/toggles"
	"qits.wohlben.eu/qits-integrations-golib/workspacefill"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
)

type bearer struct{}

func (bearer) Token(context.Context) (string, error) { return "t", nil }

func TestTheToggleIsAskedForTheWorkspace(t *testing.T) {
	var origins []string
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/toggles/api/toggle/workspaces-fill-from-mirror/boolean" {
			t.Errorf("asked %s", r.URL.Path)
		}
		origins = append(origins, r.Header.Get(httpx.HeaderOrigin))
		w.WriteHeader(status)
		if r.Header.Get(httpx.HeaderOnBehalfOf) == "workspace-17" {
			_, _ = w.Write([]byte("true"))
		} else {
			_, _ = w.Write([]byte("false"))
		}
	}))
	defer srv.Close()
	opts := lifecycle.ToggleOptions(bearer{})
	opts.URL, opts.AllowedHosts = srv.URL, []string{srv.URL}
	c, err := toggles.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	fills := lifecycle.FillsFromMirror(c)
	// The request of a person, whose chain has an answer already.
	request := httpx.With(ctx, httpx.Incoming{OnBehalfOf: "alice", OriginTraceID: "0af7651916cd43dd8448eb211c80319c"})
	if !fills(request, 17) || fills(request, 18) || !fills(request, 17) {
		t.Fatal("it does not go by the workspace")
	}
	slices.Sort(origins)
	if len(slices.Compact(origins)) != 3 || slices.Contains(origins, "") || slices.Contains(origins, "0af7651916cd43dd8448eb211c80319c") {
		t.Fatalf("a chain is asked in twice, and would get its old answer: %v", origins)
	}
	for _, status = range []int{http.StatusBadRequest, http.StatusInternalServerError} {
		if fills(request, 17) {
			t.Fatalf("on with a %d", status)
		}
	}
	srv.Close()
	if fills(request, 17) {
		t.Fatal("on without an answer")
	}
}

func TestTheToggleDecidesAtEachNewPlacement(t *testing.T) {
	e := filled(t, lt.NodeLab)
	var on bool
	var asked []int64
	e.Service.FillFromMirror = func(_ context.Context, id int64) bool { asked = append(asked, id); return on }
	projects := e.Service.FillProjects
	e.Service.FillProjects = func(context.Context) ([]workspacefill.Project, error) { return nil, errors.New("asked for nothing") }
	w := startedOnNodes(t, e)
	if len(e.Nodes.FillPuts()) != 0 || !slices.Equal(asked, []int64{w.ID}) {
		t.Fatalf("off: %d fillings, asked for %v", len(e.Nodes.FillPuts()), asked)
	}
	// A stop and start is no new placement: it keeps its volume.
	on, e.Service.FillProjects = true, projects
	if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	startedOnNodes2(t, e, w.ID)
	if len(e.Nodes.FillPuts()) != 0 || len(asked) != 1 {
		t.Fatalf("a stop and start: %d fillings, asked for %v", len(e.Nodes.FillPuts()), asked)
	}
	recreate(t, e, w.ID)
	e.Nodes.Forget(w.ContainerID.String())
	w = startsNow(t, e, w)
	if len(e.Nodes.FillPuts()) != 1 {
		t.Fatal("a recreate with the toggle on does not fill")
	}
	// Off again: the next placement has a volume.
	on = false
	recreate(t, e, w.ID)
	e.Nodes.Forget(w.ContainerID.String())
	startsNow(t, e, w)
	puts := e.Nodes.WorkspacePuts()
	last := puts[len(puts)-1].Request
	hasWorkspaceDir := slices.ContainsFunc(last.Directories, func(d nodescontrol.Directory) bool { return d.Path == "/workspace" })
	if len(e.Nodes.FillPuts()) != 1 || hasWorkspaceDir || len(last.Directories) == 0 || len(last.Volumes) != 1 || mount(t, last.Volumes, "/workspace").Name != "workspace" {
		t.Fatalf("off again: %+v", last)
	}
}
