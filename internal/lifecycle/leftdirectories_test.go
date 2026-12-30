package lifecycle_test

import (
	"math"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"qits.wohlben.eu/qits-integrations-golib/workspacefill"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

func allDirectories(t *testing.T, e *lt.Env) []store.WorkspaceDirectory {
	t.Helper()
	rows, err := e.Service.DB.Query(ctx, `select id, workspace_id, node, directory, created_at, used_at, ended_at, ended_directory, moved_at,
		tell_before_delete, filing_at, told_at, issue from workspace_directory order by created_at`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []store.WorkspaceDirectory
	for rows.Next() {
		var d store.WorkspaceDirectory
		if err := rows.Scan(&d.ID, &d.WorkspaceID, &d.Node, &d.Directory, &d.CreatedAt, &d.UsedAt, &d.EndedAt, &d.EndedDirectory, &d.MovedAt,
			&d.TellBeforeDelete, &d.FilingAt, &d.ToldAt, &d.Issue); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

func deskInDirectory(t *testing.T, e *lt.Env) store.Workspace {
	t.Helper()
	d := desk(t, e)
	if _, err := e.Service.DB.Exec(ctx, "update workspace set repository_project = 'billing', repository_name = 'invoices' where id = $1", d.ID); err != nil {
		t.Fatal(err)
	}
	return row(t, e, d.ID)
}

// A desk that leaves a node in maintenance marks its used directory for notice, keeps it past 7 days
// while unfiled (even if filing fails or Issues is nil), files one issue naming the current node and
// ended directory, and deletes it 7 days after told_at.
func TestDeskLeavingMaintenanceNotifiesBeforeDelete(t *testing.T) {
	e := filled(t, lt.NodeNas, lt.NodeLab)
	e.FillFromMirror(lt.NodeNas, lt.NodeLab)
	d := deskInDirectory(t, e)
	if str(d.Node) != lt.NodeNas {
		t.Fatalf("desk started on %s, want %s", str(d.Node), lt.NodeNas)
	}
	other := otherProcess(t, e)
	other.Subject, other.TargetReserves = lt.Subject, e.Reserves
	pass := clock(e, other)

	until, _ := inHours(2)
	stops(e, until, d.ID)
	e.Service.ReconcileContainers(ctx)

	ds := allDirectories(t, e)
	if len(ds) != 1 || !ds[0].TellBeforeDelete || ds[0].EndedAt == nil || ds[0].UsedAt == nil || ds[0].ToldAt != nil {
		t.Fatalf("after deskElsewhere: %+v", ds)
	}
	left := ds[0]

	// Desk moves to lab.
	hasEnded(e, d.ContainerID.String())
	e.Service.StartWaiting(ctx)
	runs(t, e, d.ID)

	// Maintenance ends on nas, and 8 days pass without s.Issues set: SweepDirectories renames the directory
	// non-destructively, but refuses to delete it before told_at is set.
	e.Nodes.EndMaintenance(lt.NodeNas)
	pass(8 * 24 * time.Hour)
	e.Service.TellOfDeskWaits(ctx)
	e.Service.SweepDirectories(ctx)
	ds = allDirectories(t, e)
	if ds[0].MovedAt == nil || ds[0].ToldAt != nil {
		t.Fatalf("expected renamed but not told: %+v", ds[0])
	}
	e.Service.SweepDirectories(ctx)
	if ds = allDirectories(t, e); len(ds) != 2 || ds[0].ID != left.ID {
		t.Fatalf("directory was deleted before notice: %+v", ds)
	}

	// Filing fails: fail closed, told_at stays nil and directory is still not deleted.
	filed := &issues{refuses: "projects unavailable", status: 503}
	e.Service.Issues, other.Issues = filed, filed
	e.Service.TellOfDeskWaits(ctx)
	e.Service.SweepDirectories(ctx)
	if ds = allDirectories(t, e); len(ds) != 2 || ds[0].ID != left.ID || ds[0].ToldAt != nil {
		t.Fatalf("directory was told or deleted on failure: %+v", ds[0])
	}

	// Node is renamed before filing succeeds: followNodes updates workspace_directory.node so the issue names the current node.
	e.Nodes.Rename(lt.NodeNas, "nas-renamed")
	filed.refuses = ""
	pass(3 * time.Minute) // past deskIssueRetry
	e.Service.TellOfDeskWaits(ctx)
	other.TellOfDeskWaits(ctx)

	if len(filed.filed) != 1 {
		t.Fatalf("expected 1 issue, got %+v", filed.filed)
	}
	got := filed.filed[0]
	if !strings.HasPrefix(got.title, "The desk of billing left its directory behind at ") {
		t.Fatalf("unexpected title: %q", got.title)
	}
	desc := strings.TrimPrefix(got.text, "billing: ")
	if utf8.RuneCountInString(desc) > 280 {
		t.Fatalf("description exceeds 280 chars (%d): %q", utf8.RuneCountInString(desc), desc)
	}
	if !strings.Contains(desc, "nas-renamed") || !strings.Contains(desc, *left.EndedDirectory) || !strings.Contains(desc, lt.Itoa(d.ID)) {
		t.Fatalf("description missing node/dir/workspace: %q", desc)
	}

	ds = allDirectories(t, e)
	if ds[0].ToldAt == nil || str(ds[0].Issue) == "" || ds[0].Node != "nas-renamed" {
		t.Fatalf("expected told_at, issue, and renamed node: %+v", ds[0])
	}

	// Still kept 1 minute before 7 days after told_at.
	pass(7*24*time.Hour - time.Minute)
	e.Service.SweepDirectories(ctx)
	if ds = allDirectories(t, e); len(ds) != 2 || ds[0].ID != left.ID {
		t.Fatalf("deleted before 7 days after told_at: %+v", ds)
	}

	// Deleted once 7 days after told_at have elapsed.
	pass(time.Minute)
	e.Service.SweepDirectories(ctx)
	ds = allDirectories(t, e)
	if len(ds) != 1 || ds[0].ID == left.ID {
		t.Fatalf("expected left directory to be deleted 7 days after told_at: %+v", ds)
	}
	cleanPuts := e.Nodes.CleanPuts()
	lastCmd := cleanPuts[len(cleanPuts)-1].Request.Command
	if i := slices.Index(lastCmd, "delete"); i < 0 || lastCmd[i+1] != *left.EndedDirectory {
		t.Fatalf("expected delete of %s, got %q", *left.EndedDirectory, lastCmd)
	}
}

// A lost OpenIssue answer or two processes running TellOfDeskWaits file at most one issue.
func TestDeskLeavingMaintenanceIdempotentIssueFiling(t *testing.T) {
	e := filled(t, lt.NodeNas, lt.NodeLab)
	e.FillFromMirror(lt.NodeNas, lt.NodeLab)
	d := deskInDirectory(t, e)
	other := otherProcess(t, e)
	other.Subject, other.TargetReserves = lt.Subject, e.Reserves
	filed := &issues{lost: true}
	e.Service.Issues, other.Issues = filed, filed
	pass := clock(e, other)

	until, _ := inHours(2)
	stops(e, until, d.ID)
	e.Service.ReconcileContainers(ctx)

	// Process 1 files the issue, but the HTTP response is lost.
	e.Service.TellOfDeskWaits(ctx)
	if len(filed.filed) != 1 || filed.asked != 1 {
		t.Fatalf("expected 1 filed issue after lost answer: %+v (asked=%d)", filed.filed, filed.asked)
	}
	// Process 2 runs immediately within deskIssueRetry: claim blocks it from calling OpenIssue.
	other.TellOfDeskWaits(ctx)
	if len(filed.filed) != 1 || filed.asked != 1 {
		t.Fatalf("second process should not re-file within retry window: asked=%d", filed.asked)
	}
	// After deskIssueRetry, retry finds the open issue via FindOpenIssue without creating a duplicate.
	pass(3 * time.Minute)
	e.Service.TellOfDeskWaits(ctx)
	other.TellOfDeskWaits(ctx)
	if len(filed.filed) != 1 || filed.asked != 1 {
		t.Fatalf("duplicate issue filed on retry: filed=%d asked=%d", len(filed.filed), filed.asked)
	}
	ds := allDirectories(t, e)
	if len(ds) != 1 || ds[0].ToldAt == nil || str(ds[0].Issue) != "0" {
		t.Fatalf("expected told_at and issue 0: %+v", ds)
	}
}

// Unused directories on a maintenance node are not marked for notice and keep normal deletion behavior.
func TestDeskLeavingMaintenanceUnusedDirectoryNotMarked(t *testing.T) {
	e := filled(t, lt.NodeNas, lt.NodeLab)
	e.FillFromMirror(lt.NodeNas, lt.NodeLab)
	d := deskInDirectory(t, e)
	// Simulate an unused directory row (used_at IS NULL).
	if _, err := e.Service.DB.Exec(ctx, "update workspace_directory set used_at = null where workspace_id = $1", d.ID); err != nil {
		t.Fatal(err)
	}
	filed := &issues{}
	e.Service.Issues = filed
	pass := clock(e)

	until, _ := inHours(2)
	stops(e, until, d.ID)
	e.Service.ReconcileContainers(ctx)

	ds := allDirectories(t, e)
	if len(ds) != 1 || ds[0].TellBeforeDelete || ds[0].EndedAt == nil {
		t.Fatalf("unused directory should not have tell_before_delete: %+v", ds)
	}
	e.Service.TellOfDeskWaits(ctx)
	if len(filed.filed) != 0 {
		t.Fatalf("unused directory should not file an issue: %+v", filed.filed)
	}
	e.Nodes.EndMaintenance(lt.NodeNas)
	pass(8 * 24 * time.Hour)
	e.Service.SweepDirectories(ctx) // move
	e.Service.SweepDirectories(ctx) // delete
	if ds = allDirectories(t, e); len(ds) != 0 {
		t.Fatalf("unused directory should be deleted after 7 days: %+v", ds)
	}
}

// Explicit ends (GiveUpPlacement, Delete, Discard) keep tell_before_delete = false.
func TestExplicitEndsKeepTellBeforeDeleteFalse(t *testing.T) {
	for name, end := range map[string]func(e *lt.Env, id int64) error{
		"give-up":          func(e *lt.Env, id int64) error { return e.Service.GiveUpPlacement(ctx, id, "alice") },
		"delete-container": func(e *lt.Env, id int64) error { return e.Service.Delete(ctx, id, "alice") },
		"discard":          func(e *lt.Env, id int64) error { return e.Service.Discard(ctx, id, "over") },
	} {
		t.Run(name, func(t *testing.T) {
			e := filled(t, lt.NodeLab)
			d := deskInDirectory(t, e)
			filed := &issues{}
			e.Service.Issues = filed
			if err := end(e, d.ID); err != nil {
				t.Fatal(err)
			}
			ds := allDirectories(t, e)
			if len(ds) != 1 || ds[0].TellBeforeDelete || ds[0].EndedAt == nil {
				t.Fatalf("explicit end marked tell_before_delete: %+v", ds)
			}
			e.Service.TellOfDeskWaits(ctx)
			if len(filed.filed) != 0 {
				t.Fatalf("explicit end filed an issue: %+v", filed.filed)
			}
		})
	}
}

func TestLeftDirectoryIssueTextFitsWithin280Chars(t *testing.T) {
	dir := workspacefill.Directory("ws-9223372036854775807")
	ended := dir + ".ended-20261230T130000.123456Z"
	longNode := strings.Repeat("node-with-a-very-long-name-", 4) + "`backtick`"
	now := time.Now().UTC()

	for name, movedAt := range map[string]*time.Time{"unmoved": nil, "moved": &now} {
		t.Run(name, func(t *testing.T) {
			d := store.WorkspaceDirectory{
				WorkspaceID:    math.MaxInt64,
				Node:           longNode,
				Directory:      dir,
				EndedDirectory: &ended,
				MovedAt:        movedAt,
			}
			text := lifecycle.LeftDirectoryIssueText(d)
			if n := utf8.RuneCountInString(text); n > 280 {
				t.Fatalf("length %d > 280: %q", n, text)
			}
			if strings.Contains(text, "`") {
				t.Fatalf("contains backtick: %q", text)
			}
			if !strings.Contains(text, "9223372036854775807") || !strings.Contains(text, ended) {
				t.Fatalf("missing workspace ID or ended directory: %q", text)
			}
			if movedAt == nil && !strings.Contains(text, dir) {
				t.Fatalf("unmoved text missing original directory: %q", text)
			}
		})
	}
}
