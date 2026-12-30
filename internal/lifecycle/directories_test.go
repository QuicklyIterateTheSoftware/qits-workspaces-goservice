package lifecycle_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/workspacefill"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// filled is an Env whose new workspaces are filled from the mirror of node lab.
func filled(t *testing.T, nodes ...string) *lt.Env {
	t.Helper()
	e := onNodes(t, nodes...)
	lifecycle.SetPause(e.Service, 5*time.Millisecond)
	e.FillFromMirror(lt.NodeLab)
	return e
}

func directoryOf(id int64) string { return workspacefill.Directory("ws-" + lt.Itoa(id)) }

// directories are the rows of workspace_directory.
func directories(t *testing.T, e *lt.Env) []store.WorkspaceDirectory {
	t.Helper()
	rows, err := e.Service.DB.Query(ctx, "select id, workspace_id, node, directory, used_at, ended_at, ended_directory, moved_at from workspace_directory order by created_at")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []store.WorkspaceDirectory
	for rows.Next() {
		var d store.WorkspaceDirectory
		if err := rows.Scan(&d.ID, &d.WorkspaceID, &d.Node, &d.Directory, &d.UsedAt, &d.EndedAt, &d.EndedDirectory, &d.MovedAt); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

func inDirectory(t *testing.T, p lt.Put, id int64) {
	t.Helper()
	want := nodescontrol.Directory{Source: directoryOf(id), Path: "/workspace"}
	if d := dirMount(t, p.Request.Directories, "/workspace"); d != want || len(p.Request.Volumes) != 0 || len(p.Request.SharedVolumes) != 0 {
		t.Fatalf("the workspace mounts %+v, volumes %+v, shared %+v", p.Request.Directories, p.Request.Volumes, p.Request.SharedVolumes)
	}
}

func TestANewWorkspaceIsFilledFromTheMirrorOfItsNode(t *testing.T) {
	e := filled(t, lt.NodeNas, lt.NodeLab)
	w := startedOnNodes(t, e)
	if str(w.Node) != lt.NodeLab {
		t.Fatalf("it is on %s, which keeps no mirror", str(w.Node))
	}
	fills := e.Nodes.FillPuts()
	if len(fills) != 1 {
		t.Fatalf("%d filling containers", len(fills))
	}
	r := fills[0].Request
	command, err := workspacefill.Command("ws-"+lt.Itoa(w.ID), "https://githost.qits."+lt.Domain+"/git", []workspacefill.Project{
		{ID: lt.PlatformProjectID, Slug: "qits", Wrapper: "qits-qits"}, {ID: lt.ProjectID, Slug: "billing", Wrapper: "invoices"}})
	if err != nil {
		t.Fatal(err)
	}
	got := append(slices.Clone(r.Entrypoint), r.Command...)
	if len(got) < len(command) || !slices.Equal(got[len(got)-len(command):], command) {
		t.Fatalf("the filling command ends with %q", got[max(0, len(got)-8):])
	}
	// One mount: a hard link leads to no other. And non-root, without the credential volume.
	if r.User != "1000:1000" || r.MemoryMb != 1024 || r.Node != lt.NodeLab || len(r.Volumes)+len(r.SharedVolumes)+len(r.Secrets) != 0 ||
		len(r.Directories) != 1 || r.Directories[0] != (nodescontrol.Directory{Source: workspacefill.Root, Path: workspacefill.Root}) {
		t.Fatalf("the filling container is %+v", r)
	}
	if !e.Nodes.GaveUp(fills[0].ID) {
		t.Fatal("the filling container was not given up")
	}
	puts := e.Nodes.WorkspacePuts()
	if len(puts) != 1 {
		t.Fatalf("%d workspace containers", len(puts))
	}
	inDirectory(t, puts[0], w.ID)
	if len(e.Nodes.PreparePuts()) != 1 {
		t.Fatal("the shared volumes were not made ready")
	}
	if ds := directories(t, e); len(ds) != 1 || ds[0].Node != lt.NodeLab || ds[0].UsedAt == nil || ds[0].EndedAt != nil {
		t.Fatalf("directories: %+v", ds)
	}
}

// Until it is turned on, and for a repository that is no wrapper, everything is as before.
func TestAWorkspaceThatIsNotFilledKeepsItsVolume(t *testing.T) {
	for name, change := range map[string]func(e *lt.Env){
		"off": func(e *lt.Env) { e.Service.FillFromMirror = nil },
		"no wrapper": func(e *lt.Env) {
			r := e.Repos.Byid[lt.RepoID]
			r.Name = "billing-service"
			e.Repos.Byid[lt.RepoID] = r
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := filled(t, lt.NodeLab)
			change(e)
			startedOnNodes(t, e)
			r := e.Nodes.WorkspacePuts()[0].Request
			hasWorkspaceDir := slices.ContainsFunc(r.Directories, func(d nodescontrol.Directory) bool { return d.Path == "/workspace" })
			if hasWorkspaceDir || mount(t, r.Volumes, "/workspace").Name != "workspace" || len(e.Nodes.FillPuts()) != 0 || len(directories(t, e)) != 0 {
				t.Fatalf("it mounts %+v and %+v", r.Volumes, r.Directories)
			}
		})
	}
}

func TestAWorkspaceWithAVolumeKeepsItWhenTheFillingIsTurnedOn(t *testing.T) {
	e := onNodes(t, lt.NodeLab)
	w := startedOnNodes(t, e)
	e.FillFromMirror(lt.NodeLab)
	if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	puts := e.Nodes.WorkspacePuts()
	last := puts[len(puts)-1].Request
	hasWorkspaceDir := slices.ContainsFunc(last.Directories, func(d nodescontrol.Directory) bool { return d.Path == "/workspace" })
	if len(puts) != 2 || hasWorkspaceDir || len(last.Volumes) != 1 || len(e.Nodes.FillPuts()) != 0 {
		t.Fatalf("%d requests, the last %+v", len(puts), last)
	}
}

func TestTheNextNodeWhenTheMirrorLacksAWrapper(t *testing.T) {
	for name, broken := range map[string]func(n *lt.NodesControl){
		"busy":    func(n *lt.NodesControl) { n.FillExit[lt.NodeLab] = workspacefill.Busy },
		"exit 3":  func(n *lt.NodesControl) { n.FillExit[lt.NodeLab] = workspacefill.NotInMirror },
		"no root": func(n *lt.NodesControl) { n.Unfillable[lt.NodeLab] = true },
	} {
		t.Run(name, func(t *testing.T) {
			e := filled(t, lt.NodeLab, lt.NodeNas)
			e.FillFromMirror(lt.NodeLab, lt.NodeNas)
			broken(e.Nodes)
			w := startedOnNodes(t, e)
			if str(w.Node) != lt.NodeNas || len(e.Nodes.FillPuts()) != 2 {
				t.Fatalf("it is on %s after %d fillings", str(w.Node), len(e.Nodes.FillPuts()))
			}
			// What was begun on lab is cleaned up like any other.
			ds := directories(t, e)
			if len(ds) != 2 || ds[0].Node != lt.NodeLab || ds[0].EndedAt == nil || ds[1].EndedAt != nil {
				t.Fatalf("directories: %+v", ds)
			}
		})
	}
}

func TestNoMirrorNoWorkspace(t *testing.T) {
	for name, c := range map[string]struct {
		change func(e *lt.Env)
		says   string
	}{
		"none has one":     {func(e *lt.Env) { e.FillFromMirror() }, "node lab has no git mirror"},
		"a wrapper is not": {func(e *lt.Env) { e.Nodes.FillExit[lt.NodeLab] = 3 }, "node lab has not every project in its mirror yet"},
	} {
		t.Run(name, func(t *testing.T) {
			e := filled(t, lt.NodeLab)
			c.change(e)
			w := slot(t, e)
			_, err := e.Service.Start(ctx, w.ID)
			r := refusal(t, err, 409, lifecycle.CodeNoSpace)
			got := row(t, e, w.ID)
			if !strings.Contains(r.Message, c.says) || got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() ||
				!strings.Contains(str(got.RuntimeError), c.says) || len(e.Nodes.WorkspacePuts()) != 0 {
				t.Fatalf("%s; the row is %s: %s", r.Message, got.RuntimeStatus, str(got.RuntimeError))
			}
		})
	}
}

func TestAFillingThatFailsFailsTheStart(t *testing.T) {
	e := filled(t, lt.NodeLab)
	e.Nodes.FillExit[lt.NodeLab], e.Nodes.PrepareLog = 1, []string{"fatal: failed to create link"}
	w := slot(t, e)
	_, _ = e.Service.Start(ctx, w.ID)
	got := row(t, e, w.ID)
	if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() || !strings.Contains(str(got.RuntimeError), "failed to create link") {
		t.Fatalf("the row is %s: %s", got.RuntimeStatus, str(got.RuntimeError))
	}
}

func TestStopAndStartKeepTheDirectoryWithoutTheMirror(t *testing.T) {
	e := filled(t, lt.NodeLab)
	w := startedOnNodes(t, e)
	if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	e.Reserves.List = nil
	e.Service.FillFromMirror = nil
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	puts := e.Nodes.WorkspacePuts()
	if len(puts) != 2 || puts[1].ID != puts[0].ID || len(e.Nodes.FillPuts()) != 1 {
		t.Fatalf("%d requests and %d fillings", len(puts), len(e.Nodes.FillPuts()))
	}
	inDirectory(t, puts[1], w.ID)
	if ds := directories(t, e); len(ds) != 1 || ds[0].EndedAt != nil {
		t.Fatalf("directories: %+v", ds)
	}
}

// nodes-control forgot the container; nobody asked for the directory's end, and it may hold work.
func TestALostContainerKeepsItsDirectory(t *testing.T) {
	e := filled(t, lt.NodeLab)
	w := startedOnNodes(t, e)
	e.Nodes.Forget(w.ContainerID.String())
	e.Service.ReconcileContainers(ctx)
	if got := row(t, e, w.ID); got.ContainerID != nil || !strings.Contains(str(got.RuntimeError), "the same /workspace") {
		t.Fatalf("the row names %v: %s", got.ContainerID, str(got.RuntimeError))
	}
	// Even with another node first in the list.
	e.PlaceOn(t, lt.NodeNas, lt.NodeLab)
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	puts := e.Nodes.WorkspacePuts()
	if len(puts) != 2 || puts[1].ID == puts[0].ID || puts[1].Request.Node != lt.NodeLab || len(e.Nodes.FillPuts()) != 1 {
		t.Fatalf("puts: %+v", puts)
	}
	inDirectory(t, puts[1], w.ID)
}

func TestARecreateEndsTheDirectoryAndFillsANewOne(t *testing.T) {
	e := filled(t, lt.NodeLab)
	w := startedOnNodes(t, e)
	recreate(t, e, w.ID)
	if ds := directories(t, e); len(ds) != 1 || ds[0].EndedAt == nil || !e.Service.StartWaiting(ctx) || len(e.Nodes.FillPuts()) != 1 {
		t.Fatalf("while the old container ends: %+v", ds)
	}
	e.Nodes.Forget(w.ContainerID.String())
	startsNow(t, e, w)
	ds := directories(t, e)
	if len(ds) != 2 || ds[0].EndedAt == nil || ds[0].MovedAt == nil || ds[1].EndedAt != nil || ds[1].UsedAt == nil {
		t.Fatalf("directories: %+v", ds)
	}
	if !strings.HasPrefix(str(ds[0].EndedDirectory), directoryOf(w.ID)+".ended-") {
		t.Fatalf("it is renamed to %s", str(ds[0].EndedDirectory))
	}
	fills := e.Nodes.FillPuts()
	if len(fills) != 2 {
		t.Fatalf("%d fillings", len(fills))
	}
	// The old one goes away in the same container, before the filling: else that would find it there.
	command := fills[1].Request.Command
	if i := slices.Index(command, "move"); i < 0 || command[i+1] != directoryOf(w.ID) || command[i+2] != str(ds[0].EndedDirectory) || command[i+3] != "bash" {
		t.Fatalf("the second filling is %q", command)
	}
	if slices.Contains(fills[0].Request.Command, "move") || slices.Contains(command, "delete") {
		t.Fatal("something was renamed or deleted that must not be")
	}
}

// A waiting start whose node cannot fill: not a filling container a minute, and no word of room.
func TestAWaitingStartDoesNotFillEveryMinute(t *testing.T) {
	e := filled(t, lt.NodeLab)
	pass := clock(e)
	w := startedOnNodes(t, e)
	recreate(t, e, w.ID)
	e.Nodes.Forget(w.ContainerID.String())
	e.Nodes.FillExit[lt.NodeLab] = workspacefill.NotInMirror
	for range 4 {
		e.Service.StartWaiting(ctx)
		got := waits(t, e, w.ID, "node lab has not every project in its mirror yet")
		if why := str(got.RuntimeError); !strings.HasSuffix(why, "; it is tried again by itself") || strings.Contains(why, "room") {
			t.Fatalf("it says %q", why)
		}
		pass(time.Minute + time.Second)
	}
	if n := len(e.Nodes.FillPuts()); n != 2 {
		t.Fatalf("%d fillings in 4 minutes, the first of the old container", n)
	}
	// The same for another start, and then the node is asked again.
	other := slot(t, e)
	_, err := e.Service.Start(ctx, other.ID)
	if refusal(t, err, 409, lifecycle.CodeNoSpace); len(e.Nodes.FillPuts()) != 2 {
		t.Fatal("another start asked the node again")
	}
	delete(e.Nodes.FillExit, lt.NodeLab)
	pass(time.Minute)
	startsNow(t, e, w)
}

// A filling may wait minutes for its lock: the sweep must not take the start's token meanwhile.
// endFilling ends the filling container that runs, with exit code 0.
func endFilling(t *testing.T, e *lt.Env) {
	t.Helper()
	fills, exit := e.Nodes.FillPuts(), 0
	if !e.Nodes.Set(fills[len(fills)-1].ID, func(c *nodescontrol.Container) { c.State, c.ExitCode = nodescontrol.StateExited, &exit }) {
		t.Fatal("there is no filling container")
	}
}

// The CLI waits 30 seconds and a browser tab can be closed: the filling takes minutes and goes on.
func TestAFillingOutlivesTheRequest(t *testing.T) {
	e := filled(t, lt.NodeLab)
	e.Nodes.FillsLong = true
	lifecycle.SetAnswerWithin(e.Service, 50*time.Millisecond)
	e.Service.Settings.FillTimeout = time.Minute
	w := slot(t, e)
	request, gone := context.WithCancel(ctx)
	p, err := e.Service.Start(request, w.ID)
	if err != nil || p == "" {
		t.Fatalf("the start answers %q, %v", p, err)
	}
	gone()
	eventually(t, "the filling", func() bool { return len(e.Nodes.FillPuts()) == 1 })
	if again, err := e.Service.Start(ctx, w.ID); err != nil || again != p {
		t.Fatalf("another start answers %q, %v, not %q", again, err, p)
	}
	// However long it takes, it is not dead while this process makes it.
	now := time.Now()
	lifecycle.SetClock(e.Service, func() time.Time { return now })
	e.Service.ReconcileLeases(ctx)
	now = now.Add(time.Hour)
	e.Service.ReconcileLeases(ctx)
	if got := row(t, e, w.ID); got.CommissionedTokenID == nil || got.RuntimeError != nil {
		t.Fatalf("it was ended: %s", str(got.RuntimeError))
	}
	endFilling(t, e)
	eventually(t, "the container", func() bool { return row(t, e, w.ID).Node != nil })
	if len(e.Nodes.FillPuts()) != 1 || len(e.Nodes.WorkspacePuts()) != 1 {
		t.Fatalf("%d fillings, %d containers", len(e.Nodes.FillPuts()), len(e.Nodes.WorkspacePuts()))
	}
}

func TestAStopDuringTheFillingEndsTheStart(t *testing.T) {
	e := filled(t, lt.NodeLab)
	e.Nodes.FillsLong = true
	lifecycle.SetAnswerWithin(e.Service, 50*time.Millisecond)
	e.Service.Settings.FillTimeout = time.Minute
	w := slot(t, e)
	p, err := e.Service.Start(ctx, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the filling", func() bool { return len(e.Nodes.FillPuts()) == 1 })
	if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	endFilling(t, e)
	eventually(t, "the end of the start", func() bool {
		return e.Nodes.GaveUp(e.Nodes.FillPuts()[0].ID) && e.Service.Processes.ActiveFor(w.ID) == ""
	})
	time.Sleep(50 * time.Millisecond)
	if got := row(t, e, w.ID); len(e.Nodes.WorkspacePuts()) != 0 || got.Node != nil || got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() {
		t.Fatalf("it started all the same, in process %s: %s on %s", p, got.RuntimeStatus, str(got.Node))
	}
}

// Others hold the node's lock: asked again after a minute, not after five.
func TestABusyNodeIsAskedAgainAfterAMinute(t *testing.T) {
	e := filled(t, lt.NodeLab)
	pass := clock(e)
	e.Nodes.FillExit[lt.NodeLab] = workspacefill.Busy
	w := slot(t, e)
	for i, c := range []struct {
		after time.Duration
		fills int
	}{{0, 1}, {59 * time.Second, 1}, {2 * time.Second, 2}} {
		pass(c.after)
		_, err := e.Service.Start(ctx, w.ID)
		if r := refusal(t, err, 409, lifecycle.CodeNoSpace); !strings.Contains(r.Message, "still filling other workspaces") || len(e.Nodes.FillPuts()) != c.fills {
			t.Fatalf("start %d: %d fillings: %s", i+1, len(e.Nodes.FillPuts()), r.Message)
		}
	}
	if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() {
		t.Fatalf("the row is %s", got.RuntimeStatus)
	}
}

// nodes-control lost the container, so the row names none, and the directory ends all the same.
func TestTheDirectoryOfALostContainerEnds(t *testing.T) {
	for name, end := range map[string]func(e *lt.Env, id int64) error{
		"delete":   func(e *lt.Env, id int64) error { return e.Service.Delete(ctx, id, "alice") },
		"recreate": func(e *lt.Env, id int64) error { _, err := e.Service.Recreate(ctx, id, "", "alice"); return err },
	} {
		t.Run(name, func(t *testing.T) {
			e := filled(t, lt.NodeLab)
			w := startedOnNodes(t, e)
			e.Nodes.Forget(w.ContainerID.String())
			e.Service.ReconcileContainers(ctx)
			if got := row(t, e, w.ID); got.ContainerID != nil {
				t.Fatal("the container is not lost")
			}
			if err := end(e, w.ID); err != nil {
				t.Fatal(err)
			}
			if ds := directories(t, e); len(ds) == 0 || ds[0].EndedAt == nil {
				t.Fatalf("directories: %+v", ds)
			}
		})
	}
}

func TestAStartThatFillsForLongIsNotTakenForDead(t *testing.T) {
	e := filled(t, lt.NodeLab)
	e.Service.Settings.FillTimeout, e.Service.Settings.PrepareTimeout = 8*time.Minute, 2*time.Minute
	pass := clock(e)
	w := slot(t, e)
	for _, sql := range []string{
		"update workspace set commissioned_token_id = 'filling' where id = $1",
		"insert into workspace_directory (id, workspace_id, node, directory, created_at) values (gen_random_uuid(), $1, 'lab', '" + workspacefill.Workspaces + "/ws', now())",
	} {
		if _, err := e.Service.DB.Exec(ctx, sql, w.ID); err != nil {
			t.Fatal(err)
		}
	}
	e.Service.ReconcileLeases(ctx)
	pass(9 * time.Minute)
	e.Service.ReconcileLeases(ctx)
	if got := row(t, e, w.ID); str(got.CommissionedTokenID) != "filling" {
		t.Fatalf("it was ended: %s", str(got.RuntimeError))
	}
	pass(time.Minute)
	e.Service.ReconcileLeases(ctx)
	if got := row(t, e, w.ID); got.CommissionedTokenID != nil {
		t.Fatal("a dead start is never ended")
	}
}

func TestEveryEndOfAPlacementEndsItsDirectory(t *testing.T) {
	for name, end := range map[string]func(e *lt.Env, id int64) error{
		"delete-container": func(e *lt.Env, id int64) error { return e.Service.Delete(ctx, id, "alice") },
		"give up":          func(e *lt.Env, id int64) error { return e.Service.GiveUpPlacement(ctx, id, "alice") },
		"discard":          func(e *lt.Env, id int64) error { return e.Service.Discard(ctx, id, "over") },
	} {
		t.Run(name, func(t *testing.T) {
			e := filled(t, lt.NodeLab)
			w := startedOnNodes(t, e)
			if err := end(e, w.ID); err != nil {
				t.Fatal(err)
			}
			ds := directories(t, e)
			if len(ds) != 1 || ds[0].EndedAt == nil || ds[0].Node != lt.NodeLab || row(t, e, w.ID).Node != nil {
				t.Fatalf("directories: %+v", ds)
			}
		})
	}
}

func TestEndedDirectoriesAreDeletedAfterAWeek(t *testing.T) {
	e := filled(t, lt.NodeLab)
	w := startedOnNodes(t, e)
	e.Service.SweepDirectories(ctx)
	if len(e.Nodes.CleanPuts()) != 0 {
		t.Fatal("a directory in use was swept")
	}
	if err := e.Service.GiveUpPlacement(ctx, w.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	ended := directories(t, e)[0]
	args := func(p lt.Put) []string {
		i := slices.Index(p.Request.Command, "qits-workspace-clean")
		return p.Request.Command[i+1:]
	}
	at := func(d time.Duration) {
		lifecycle.SetClock(e.Service, func() time.Time { return ended.EndedAt.Add(d) })
		e.Service.SweepDirectories(ctx)
	}
	// Its node is away first, then the container fails: nothing is forgotten.
	e.Nodes.Unfit[lt.NodeLab] = true
	at(time.Minute)
	delete(e.Nodes.Unfit, lt.NodeLab)
	e.Nodes.CleanExit = 1
	at(2 * time.Minute)
	if d := directories(t, e)[0]; d.MovedAt != nil {
		t.Fatal("it counts as renamed")
	}
	e.Nodes.CleanExit = 0
	at(3 * time.Minute)
	puts := e.Nodes.CleanPuts()
	if want := []string{"move", ended.Directory, *ended.EndedDirectory}; !slices.Equal(args(puts[len(puts)-1]), want) || directories(t, e)[0].MovedAt == nil {
		t.Fatalf("the sweep ran %q", args(puts[len(puts)-1]))
	}
	n := len(puts)
	at(7*24*time.Hour - time.Minute)
	if len(e.Nodes.CleanPuts()) != n || len(directories(t, e)) != 1 {
		t.Fatal("it was touched before the week was over")
	}
	at(7 * 24 * time.Hour)
	puts = e.Nodes.CleanPuts()
	if want := []string{"delete", *ended.EndedDirectory}; !slices.Equal(args(puts[len(puts)-1]), want) || len(directories(t, e)) != 0 {
		t.Fatalf("after a week the sweep ran %q", args(puts[len(puts)-1]))
	}
}

// A node that was away for a week: renamed in one pass and deleted in the next. One command with both, run
// twice, would delete the workspace's next directory.
func TestADirectoryIsNeverRenamedAndDeletedInOnePass(t *testing.T) {
	e := filled(t, lt.NodeLab)
	w := startedOnNodes(t, e)
	if err := e.Service.GiveUpPlacement(ctx, w.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	ended := directories(t, e)[0]
	lifecycle.SetClock(e.Service, func() time.Time { return ended.EndedAt.Add(8 * 24 * time.Hour) })
	for i, want := range []string{"move", "delete"} {
		e.Service.SweepDirectories(ctx)
		puts := e.Nodes.CleanPuts()
		if len(puts) != i+1 {
			t.Fatalf("%d passes ran %d containers", i+1, len(puts))
		}
		command := puts[i].Request.Command
		if got := slices.DeleteFunc(slices.Clone(command), func(a string) bool { return a != "move" && a != "delete" }); !slices.Equal(got, []string{want}) {
			t.Fatalf("pass %d runs %q", i+1, got)
		}
	}
	if len(directories(t, e)) != 0 {
		t.Fatal("it is not deleted")
	}
}

func TestTheCleaningCommand(t *testing.T) {
	root := filepath.Join(t.TempDir(), "workspaces")
	live, ended := filepath.Join(root, "ws-7"), filepath.Join(root, "ws-7.ended-1")
	write := func(dir, text string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "work"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	read := func(dir string) string {
		raw, _ := os.ReadFile(filepath.Join(dir, "work"))
		return string(raw)
	}
	run := func(ok bool, args ...string) string {
		t.Helper()
		argv := lifecycle.CleanCommand(root, args...)
		out, err := exec.Command(argv[0], argv[1:]...).CombinedOutput()
		if (err == nil) != ok {
			t.Fatalf("%q: %v %s", args, err, out)
		}
		return string(out)
	}
	write(live, "old")
	if out := run(true, "move", live, ended, "echo", "filled"); out != "filled\n" || read(ended) != "old" {
		t.Fatalf("it said %q, and %s has %q", out, ended, read(ended))
	}
	// Again and late: what is at the old name now is the next workspace.
	write(live, "new")
	run(true, "move", live, ended)
	if read(live) != "new" || read(ended) != "old" {
		t.Fatalf("a second run took %q for %q", read(live), read(ended))
	}
	// The same when there was nothing to rename the first time.
	never, later := filepath.Join(root, "ws-8"), filepath.Join(root, "ws-8.ended-1")
	run(true, "move", never, later)
	write(never, "new")
	run(true, "move", never, later)
	if read(never) != "new" {
		t.Fatal("a second run took a directory that came later")
	}
	for _, dir := range []string{live, root, root + "/", ended + "/..", root + "/ws-7/x.ended-1", "/tmp/x.ended-1", ""} {
		run(false, "delete", dir)
	}
	if read(live) != "new" || read(ended) != "old" {
		t.Fatal("something was deleted that has not ended")
	}
	// While a workspace is being filled: the exit code of the filling itself, "try again". Without a directory
	// to rename the lock is left to the command that follows.
	lock, err := os.OpenFile(filepath.Join(root, ".lock"), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	argv := lifecycle.CleanCommand(root, "move", live, root+"/ws-7.ended-2")
	argv[2] = strings.Replace(argv[2], "flock -w 60", "flock -w 0", 1)
	var exit *exec.ExitError
	if err := exec.Command(argv[0], argv[1:]...).Run(); !errors.As(err, &exit) || exit.ExitCode() != workspacefill.Busy || read(live) != "new" {
		t.Fatalf("with the lock held it ended with %v", err)
	}
	if out := run(true, "echo", "filled"); out != "filled\n" {
		t.Fatalf("it said %q", out)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	run(true, "delete", ended, "delete", later)
	if _, err := os.Lstat(ended); !os.IsNotExist(err) || read(live) != "new" {
		t.Fatalf("%s is still there: %v", ended, err)
	}
}

func TestLegacyWorkspaceDirectoriesAreReadAndCleanedDuringDrain(t *testing.T) {
	e := filled(t, lt.NodeLab)
	w := slot(t, e)
	legacyDir := "/srv/qits/workspaces/ws-" + lt.Itoa(w.ID)
	if _, err := e.Service.DB.Exec(ctx,
		"insert into workspace_directory (id, workspace_id, node, directory, created_at, used_at) values (gen_random_uuid(), $1, $2, $3, now(), now())",
		w.ID, lt.NodeLab, legacyDir); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	puts := e.Nodes.WorkspacePuts()
	wantMount := nodescontrol.Directory{Source: legacyDir, Path: "/workspace"}
	if len(puts) != 1 || dirMount(t, puts[0].Request.Directories, "/workspace") != wantMount {
		t.Fatalf("legacy workspace mounts %+v", puts)
	}
	if err := e.Service.GiveUpPlacement(ctx, w.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	ended := directories(t, e)[0]
	lifecycle.SetClock(e.Service, func() time.Time { return ended.EndedAt.Add(8 * 24 * time.Hour) })
	// First pass moves, second pass deletes; both mount the legacy /srv/qits/workspaces root.
	e.Service.SweepDirectories(ctx)
	e.Service.SweepDirectories(ctx)
	cleanPuts := e.Nodes.CleanPuts()
	if len(cleanPuts) != 2 {
		t.Fatalf("expected 2 clean puts, got %d", len(cleanPuts))
	}
	wantLegacyMount := nodescontrol.Directory{Source: "/srv/qits/workspaces", Path: "/srv/qits/workspaces"}
	for i, p := range cleanPuts {
		if p.Request.User != "0" || p.Request.Environment["HOME"] != "/root" || len(p.Request.Directories) != 1 || p.Request.Directories[0] != wantLegacyMount {
			t.Fatalf("clean put %d: user=%q env=%+v dirs=%+v", i, p.Request.User, p.Request.Environment, p.Request.Directories)
		}
	}
	if len(directories(t, e)) != 0 {
		t.Fatal("legacy directory row was not deleted")
	}
}

func TestSweepDirectoriesSplitsLegacyAndCurrentBatches(t *testing.T) {
	e := filled(t, lt.NodeLab)
	// Current workspace directory on lab.
	wCurrent := startedOnNodes(t, e)
	if err := e.Service.GiveUpPlacement(ctx, wCurrent.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	// Legacy ended workspace directory on the same node lab.
	wLegacy := slot(t, e)
	legacyDir := "/srv/qits/workspaces/ws-" + lt.Itoa(wLegacy.ID)
	legacyEnded := legacyDir + ".ended-20261230T000000.000000Z"
	if _, err := e.Service.DB.Exec(ctx,
		"insert into workspace_directory (id, workspace_id, node, directory, created_at, used_at, ended_at, ended_directory) values (gen_random_uuid(), $1, $2, $3, now(), now(), now(), $4)",
		wLegacy.ID, lt.NodeLab, legacyDir, legacyEnded); err != nil {
		t.Fatal(err)
	}

	ds := directories(t, e)
	if len(ds) != 2 {
		t.Fatalf("expected 2 directory rows, got %d", len(ds))
	}
	later := ds[1].EndedAt.Add(8 * 24 * time.Hour)
	lifecycle.SetClock(e.Service, func() time.Time { return later })

	// Pass 1: move both in separate containers.
	e.Service.SweepDirectories(ctx)
	// Pass 2: delete both in separate containers.
	e.Service.SweepDirectories(ctx)

	cleanPuts := e.Nodes.CleanPuts()
	if len(cleanPuts) != 4 {
		t.Fatalf("expected 4 clean puts (current+legacy for move and delete), got %d", len(cleanPuts))
	}

	wantCurrentMount := nodescontrol.Directory{Source: workspacefill.Root, Path: workspacefill.Root}
	wantLegacyMount := nodescontrol.Directory{Source: "/srv/qits/workspaces", Path: "/srv/qits/workspaces"}
	args := func(p lt.Put) []string {
		i := slices.Index(p.Request.Command, "qits-workspace-clean")
		return p.Request.Command[i+1:]
	}

	// Pass 1 puts: [0] current move, [1] legacy move.
	// Pass 2 puts: [2] current delete, [3] legacy delete.
	for _, pass := range []struct {
		op         string
		currentPut lt.Put
		legacyPut  lt.Put
	}{
		{"move", cleanPuts[0], cleanPuts[1]},
		{"delete", cleanPuts[2], cleanPuts[3]},
	} {
		cr := pass.currentPut.Request
		if cr.User != "1000:1000" || cr.Environment["HOME"] != "" || len(cr.Directories) != 1 || cr.Directories[0] != wantCurrentMount {
			t.Fatalf("%s current put: user=%q env=%+v dirs=%+v", pass.op, cr.User, cr.Environment, cr.Directories)
		}
		if a := args(pass.currentPut); len(a) == 0 || a[0] != pass.op || !strings.HasPrefix(a[1], workspacefill.Workspaces+"/") {
			t.Fatalf("%s current args: %q", pass.op, a)
		}

		lr := pass.legacyPut.Request
		if lr.User != "0" || lr.Environment["HOME"] != "/root" || len(lr.Directories) != 1 || lr.Directories[0] != wantLegacyMount {
			t.Fatalf("%s legacy put: user=%q env=%+v dirs=%+v", pass.op, lr.User, lr.Environment, lr.Directories)
		}
		if a := args(pass.legacyPut); len(a) == 0 || a[0] != pass.op || !strings.HasPrefix(a[1], "/srv/qits/workspaces/") {
			t.Fatalf("%s legacy args: %q", pass.op, a)
		}
	}

	if len(directories(t, e)) != 0 {
		t.Fatal("directory rows were not all deleted")
	}
}
