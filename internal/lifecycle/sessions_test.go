package lifecycle_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
)

// dirMount finds the Directory mounted at path in dirs, or fails the test.
func dirMount(t *testing.T, dirs []nodescontrol.Directory, path string) nodescontrol.Directory {
	t.Helper()
	for _, d := range dirs {
		if d.Path == path {
			return d
		}
	}
	t.Fatalf("no directory mounted at %s in %+v", path, dirs)
	return nodescontrol.Directory{}
}

// sessionVolume is the one managed directory name behind all session mounts of the workspace's
// container, and of the container that made its files.
func sessionVolume(t *testing.T, e *lt.Env) string {
	t.Helper()
	puts, prepares := e.Nodes.WorkspacePuts(), e.Nodes.PreparePuts()
	name := dirMount(t, prepares[len(prepares)-1].Request.Directories, "/workspace").Name
	prefix := "/srv/qits/qits-workspaces/" + name + "/"
	mounts := 0
	for _, d := range puts[len(puts)-1].Request.Directories {
		if !strings.HasPrefix(d.Path, "/claude-home/") {
			continue
		}
		sub := strings.TrimPrefix(d.Path, "/claude-home/")
		if mounts++; d != (nodescontrol.Directory{Source: prefix + sub, Path: "/claude-home/" + sub}) {
			t.Fatalf("%+v, and the files were made in %s", d, name)
		}
	}
	if mounts != 13 {
		t.Fatalf("%d session mounts", mounts)
	}
	return name
}

func volumeOf(project string) string { return "sessions-" + project }

// inPlatformProject makes the fixture's repository the wrapper of the project qits.
func inPlatformProject(e *lt.Env) {
	r := e.Repos.Byid[lt.RepoID]
	r.Name, r.ProjectID, r.ProjectSlug = "qits-qits", lt.PlatformProjectID, lifecycle.PlatformProject
	e.Repos.Byid[lt.RepoID] = r
}

func inBilling(e *lt.Env) {
	r := e.Repos.Byid[lt.RepoID]
	r.ProjectSlug = "billing"
	e.Repos.Byid[lt.RepoID] = r
}

// A filled workspace of any project gets the session volume of the project qits, and stays one of its own
// project in everything else.
func TestAFilledWorkspaceSharesTheSessionsOfThePlatformsProject(t *testing.T) {
	e := filled(t, lt.NodeLab)
	inBilling(e)
	w := startedOnNodes(t, e)
	if got := sessionVolume(t, e); got != volumeOf(lt.PlatformProjectID) {
		t.Fatalf("the session volume is %s", got)
	}
	if got := e.Nodes.WorkspacePuts()[0].Request.Environment["QITS_WORKSPACE_DAEMON_PROJECT_ID"]; got != lt.ProjectID {
		t.Fatalf("the daemon is told the project %s", got)
	}
	if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	startedOnNodes2(t, e, w.ID)
	if got := sessionVolume(t, e); got != volumeOf(lt.PlatformProjectID) {
		t.Fatalf("after a stop the session volume is %s", got)
	}
}

// Where the path of the base clone does not name the project, or the daemon copies the former memory, the
// volume stays the project's (SharesSessions).
func TestAWorkspaceWhoseMemoryWouldMixKeepsTheVolumeOfItsProject(t *testing.T) {
	for name, change := range map[string]func(e *lt.Env){
		"not filled": func(e *lt.Env) { e.Service.FillFromMirror = nil },
		"no platform project": func(e *lt.Env) {
			e.Service.ProjectID = func(context.Context, string) (string, bool, error) { return "", false, nil }
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := filled(t, lt.NodeLab)
			inBilling(e)
			change(e)
			startedOnNodes(t, e)
			if got := sessionVolume(t, e); got != volumeOf(lt.ProjectID) {
				t.Fatalf("the session volume is %s", got)
			}
		})
	}
	t.Run("the project's own agents", func(t *testing.T) {
		e := filled(t, lt.NodeLab)
		inBilling(e)
		w := slot(t, e)
		if _, err := e.Service.DB.Exec(ctx, "update workspace set project_agents = true where id = $1", w.ID); err != nil {
			t.Fatal(err)
		}
		startedOnNodes2(t, e, w.ID)
		if got := sessionVolume(t, e); got != volumeOf(lt.ProjectID) {
			t.Fatalf("the session volume is %s", got)
		}
	})
}

// A workspace of the project qits has the volume it always had, and its start asks for no other project.
func TestAWorkspaceOfThePlatformsProjectIsAsBefore(t *testing.T) {
	for _, own := range []bool{false, true} { // a work agent's, and the desk's
		e := filled(t, lt.NodeLab)
		inPlatformProject(e)
		e.Service.ProjectID = func(context.Context, string) (string, bool, error) {
			t.Error("the start looks a project up")
			return "", false, errors.New("qits-projects is away")
		}
		w := slot(t, e)
		if _, err := e.Service.DB.Exec(ctx, "update workspace set project_agents = $2 where id = $1", w.ID, own); err != nil {
			t.Fatal(err)
		}
		startedOnNodes2(t, e, w.ID)
		if got := sessionVolume(t, e); got != volumeOf(lt.PlatformProjectID) {
			t.Fatalf("the session volume is %s", got)
		}
	}
}

// A start that cannot tell the volume fails and says why: with the project's own the agents would miss their
// sessions.
func TestAStartThatCannotTellTheSessionVolumeFails(t *testing.T) {
	e := filled(t, lt.NodeLab)
	inBilling(e)
	known := e.Service.ProjectID
	e.Service.ProjectID = func(context.Context, string) (string, bool, error) {
		return "", false, errors.New("qits-projects is away")
	}
	w := slot(t, e)
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	got := isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusFailed)
	if !strings.Contains(str(got.RuntimeError), "qits-projects is away") || got.CommissionedTokenID != nil || len(e.Nodes.WorkspacePuts()) != 0 {
		t.Fatalf("the row: %s, token %v", str(got.RuntimeError), got.CommissionedTokenID)
	}
	e.Service.ProjectID = known
	startedOnNodes2(t, e, w.ID)
}

func TestClaudeFolder(t *testing.T) {
	if got := lifecycle.ClaudeFolder("my.app"); got != "-workspace-base-my-app" {
		t.Fatal(got)
	}
}
