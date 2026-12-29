package branches_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api/apitest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/branches"
	bt "qits.wohlben.eu/qits-workspaces-goservice/internal/branches/branchestest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/feed/feedtest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/gitmirror"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

func TestMain(m *testing.M) {
	bt.IsolateGit()
	testkit.Main(m)
}

// The fixture repository: the lifecycle fixtures' invoices, on master.
const (
	repoID    = lt.RepoID
	projectID = lt.ProjectID
)

type fixture struct {
	url    string
	bare   string
	pool   *db.Pool
	bus    *testkit.Bus
	idp    *testkit.Idp
	admin  string
	kicks  *atomic.Int32
	repos  *lt.Repos
	bares  *bt.Bares
	server *branches.Service
}

func start(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{bare: bt.Origin(t, "invoices"), pool: testkit.Database(t), bus: &testkit.Bus{},
		idp: testkit.NewIdp(t), kicks: &atomic.Int32{}, bares: &bt.Bares{},
		repos: &lt.Repos{Byid: map[string]lifecycle.RepositoryWithProject{
			repoID: {ID: repoID, Name: "invoices", ProjectID: projectID, MainBranch: "master"}}}}
	f.bares.Register(repoID, f.bare)
	f.server = &branches.Service{DB: f.pool, Mirrors: bt.Mirrors(t, f.bares), Repositories: f.repos, Bus: f.bus,
		Identity: gitmirror.Identity{Name: "qits", Email: "qits@local"}, Kick: func() { f.kicks.Add(1) },
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	mux := http.NewServeMux()
	served, gate := branches.API{Service: f.server}, apitest.Gate(f.idp.Validator())
	apigen.RegisterBranchController(mux, served, gate, apitest.Failed)
	apigen.RegisterBranchResolutionController(mux, served, gate, apitest.Failed)
	apigen.RegisterGcController(mux, served, gate, apitest.Failed)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	f.url = srv.URL
	f.admin = f.idp.MintWith(t, map[string]any{"preferred_username": "alice"}, api.Admin)
	return f
}

func (f *fixture) post(t *testing.T, path, bearer string, body any) (int, map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, f.url+"/workspaces/api"+path, bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(res.Body)
	// The guard's refusals are text; every answer of the routes is JSON.
	v := map[string]any{}
	if err := json.Unmarshal(out, &v); err != nil && res.StatusCode != http.StatusUnauthorized && res.StatusCode != http.StatusForbidden {
		t.Fatalf("%d: no JSON object: %s", res.StatusCode, out)
	}
	return res.StatusCode, v
}

func (f *fixture) has(t *testing.T, branch string) bool {
	return slices.Contains(bt.Branches(t, f.bare), branch)
}

// agent stages an agent of the repository whose wrapper branch is branch.
func (f *fixture) agent(t *testing.T, branch, state, entityStatus string) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	entity := "contract-00000001-9"
	wid := uuid.NewString()
	a, err := store.New(f.pool).InsertAgent(ctx, store.InsertAgentParams{ID: uuid.New(), RepositoryID: repoID,
		WorkID: &wid, EntityID: &entity, WrapperBranch: &branch, Harness: apigen.AgentHarnessClaude.String(),
		EntityStatus: &entityStatus, CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if state != apigen.AgentStateActive.String() {
		if _, err := f.pool.Exec(ctx, "update agent_worktree set state = $1, obsolete_at = now() where id = $2", state, a.ID); err != nil {
			t.Fatal(err)
		}
	}
	return a.ID
}

func errorText(v map[string]any) string { s, _ := v["message"].(string); return s }

// --- merge (Java BranchControllerTest) ---

func TestMergeIntoTheDefaultBranchIsRefusedAndLeavesItAlone(t *testing.T) {
	f := start(t)
	bt.CommitOn(t, f.bare, "work", "master", "work.txt", "work\n")
	master := bt.Sha(t, f.bare, "master")
	for _, target := range []string{"", "master"} {
		code, body := f.post(t, "/branches/merge?repositoryId="+repoID, f.admin, map[string]any{"source": "work", "target": target})
		if code != http.StatusConflict || body["reason"] != "RELEASE_REQUIRED" ||
			!strings.HasPrefix(errorText(body), "'master' is the repository's default branch") {
			t.Fatalf("target %q: %d %v", target, code, body)
		}
	}
	if bt.Sha(t, f.bare, "master") != master || !f.has(t, "work") {
		t.Fatal("a refused merge moved master or removed the source")
	}
}

// A repository naming no main branch defaults to master, which is refused.
func TestMergeIntoMasterIsRefusedWhenTheRepositoryNamesNoMainBranch(t *testing.T) {
	f := start(t)
	f.repos.Byid[repoID] = lifecycle.RepositoryWithProject{ID: repoID, Name: "invoices", ProjectID: projectID}
	code, body := f.post(t, "/branches/merge?repositoryId="+repoID, f.admin, map[string]any{"source": "feature", "target": "master"})
	if code != http.StatusConflict || body["reason"] != "RELEASE_REQUIRED" {
		t.Fatalf("%d %v", code, body)
	}
}

func TestMergeIntoANonDefaultTargetMergesAndPushes(t *testing.T) {
	f := start(t)
	bt.CommitOn(t, f.bare, "integration", "master", "integration.txt", "integration\n")
	code, body := f.post(t, "/branches/merge?repositoryId="+repoID, f.admin, map[string]any{"source": "feature", "target": "integration"})
	if code != http.StatusOK || body["hasConflicts"] != false || body["commitHash"] == nil {
		t.Fatalf("%d %v", code, body)
	}
	if bt.Sha(t, f.bare, "integration") != body["commitHash"] {
		t.Fatalf("the host's integration is %s, the answer names %v", bt.Sha(t, f.bare, "integration"), body["commitHash"])
	}
	// feature holds a commit master lacks: it is kept.
	if body["cleanedUp"] != false || !f.has(t, "feature") {
		t.Fatalf("feature was cleaned up: %v", body)
	}
	bt.Git(t, f.bare, "merge-base", "--is-ancestor", "feature", "integration")
}

// A source already in master loses nothing when it goes: the merge deletes it.
func TestMergeCleansUpASourceThatIsFullyMerged(t *testing.T) {
	f := start(t)
	bt.CommitOn(t, f.bare, "integration", "feature", "integration.txt", "integration\n")
	code, body := f.post(t, "/branches/merge?repositoryId="+repoID, f.admin, map[string]any{"source": "merged-work", "target": "integration"})
	if code != http.StatusOK || body["cleanedUp"] != true || f.has(t, "merged-work") {
		t.Fatalf("%d %v; branches %v", code, body, bt.Branches(t, f.bare))
	}
}

// An ACTIVE agent's wrapper branch is never cleaned up after a merge.
func TestMergeKeepsAnActiveAgentsWrapperBranch(t *testing.T) {
	f := start(t)
	f.agent(t, "merged-work", apigen.AgentStateActive.String(), "IN_PROGRESS")
	bt.CommitOn(t, f.bare, "integration", "feature", "integration.txt", "integration\n")
	code, body := f.post(t, "/branches/merge?repositoryId="+repoID, f.admin, map[string]any{"source": "merged-work", "target": "integration"})
	if code != http.StatusOK || body["cleanedUp"] != false || !f.has(t, "merged-work") {
		t.Fatalf("%d %v", code, body)
	}
}

func TestMergeWithConflictsAnswersThemAndMovesNothing(t *testing.T) {
	f := start(t)
	bt.CommitOn(t, f.bare, "left", "master", "same.txt", "left\n")
	bt.CommitOn(t, f.bare, "right", "master", "same.txt", "right\n")
	before := bt.Sha(t, f.bare, "right")
	code, body := f.post(t, "/branches/merge?repositoryId="+repoID, f.admin, map[string]any{"source": "left", "target": "right"})
	if code != http.StatusOK || body["hasConflicts"] != true || body["commitHash"] != nil || body["cleanedUp"] != false {
		t.Fatalf("%d %v", code, body)
	}
	if bt.Sha(t, f.bare, "right") != before || !f.has(t, "left") {
		t.Fatal("a conflicted merge moved the target or removed the source")
	}
}

func TestMergeRefusesBadInput(t *testing.T) {
	f := start(t)
	for name, c := range map[string]struct {
		query string
		body  any
		code  int
		want  string
	}{
		"into itself":      {"?repositoryId=" + repoID, map[string]any{"source": "feature", "target": "feature"}, 400, "Cannot integrate 'feature' into itself"},
		"a flag as source": {"?repositoryId=" + repoID, map[string]any{"source": "--upload-pack=x", "target": "feature"}, 400, "Invalid source branch"},
		"a flag as target": {"?repositoryId=" + repoID, map[string]any{"source": "feature", "target": "-f"}, 400, "Invalid target branch"},
		"a range":          {"?repositoryId=" + repoID, map[string]any{"source": "master..feature", "target": "x"}, 400, "Invalid source branch"},
		"no source":        {"?repositoryId=" + repoID, map[string]any{"target": "feature"}, 400, "Invalid source branch"},
		"no body":          {"?repositoryId=" + repoID, nil, 400, "Invalid source branch"},
		"not JSON":         {"?repositoryId=" + repoID, "[", 400, ""},
		"an unknown repo":  {"?repositoryId=00000000-0000-4000-8000-000000000099", map[string]any{"source": "feature", "target": "x"}, 404, "Repository not found"},
		"a path as repo":   {"?repositoryId=../etc", map[string]any{"source": "feature", "target": "x"}, 404, "Repository not found"},
		"no repo":          {"", map[string]any{"source": "feature", "target": "x"}, 404, "Repository not found"},
	} {
		t.Run(name, func(t *testing.T) {
			var body any = c.body
			if s, ok := c.body.(string); ok {
				body = json.RawMessage(s)
			}
			code, out := f.postRaw(t, "/branches/merge"+c.query, f.admin, body)
			if code != c.code || !strings.Contains(errorText(out), c.want) {
				t.Fatalf("%d %v", code, out)
			}
		})
	}
	if !f.has(t, "feature") {
		t.Fatal("a refused request removed a branch")
	}
}

// postRaw posts a body that may not be JSON of the route's shape.
func (f *fixture) postRaw(t *testing.T, path, bearer string, body any) (int, map[string]any) {
	t.Helper()
	var raw []byte
	switch b := body.(type) {
	case nil:
	case json.RawMessage:
		raw = b
	default:
		raw, _ = json.Marshal(b)
	}
	req, _ := http.NewRequest(http.MethodPost, f.url+"/workspaces/api"+path, bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+bearer)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(res.Body)
	v := map[string]any{}
	_ = json.Unmarshal(out, &v)
	return res.StatusCode, v
}

// The merge and the cleanup take qits:admin or qits:admin-agent: an agent, a
// desk and a stranger are refused before anything runs.
func TestMergeAndCleanupAreAPersonsAPIs(t *testing.T) {
	f := start(t)
	for _, role := range []string{api.Agent, api.Desk, api.DeskAdmin, "qits:ci-run"} {
		bearer := f.idp.MintWith(t, map[string]any{"project": projectID}, role)
		for _, path := range []string{"/branches/merge", "/branches/cleanup"} {
			code, _ := f.post(t, path+"?repositoryId="+repoID, bearer, map[string]any{"source": "merged-work", "target": "feature", "branch": "merged-work"})
			if code != http.StatusForbidden {
				t.Fatalf("%s on %s: %d", role, path, code)
			}
		}
	}
	for _, role := range []string{api.AdminAgent, api.System} {
		code, _ := f.post(t, "/branches/cleanup?repositoryId="+repoID, f.idp.Mint(t, role), map[string]any{"branch": "nothing-here"})
		if code != http.StatusBadRequest {
			t.Fatalf("%s: %d", role, code)
		}
	}
	if !f.has(t, "merged-work") {
		t.Fatal("a refused caller removed a branch")
	}
}

// --- cleanup ---

func TestCleanupRemovesAFullyMergedBranch(t *testing.T) {
	f := start(t)
	code, body := f.post(t, "/branches/cleanup?repositoryId="+repoID, f.admin, map[string]any{"branch": "merged-work"})
	if code != http.StatusOK || body["success"] != true || f.has(t, "merged-work") {
		t.Fatalf("%d %v", code, body)
	}
}

func TestCleanupRefuses(t *testing.T) {
	f := start(t)
	f.agent(t, "agent-wrapper", apigen.AgentStateActive.String(), "IN_PROGRESS")
	bt.Git(t, f.bare, "branch", "-f", "agent-wrapper", "master")
	for name, c := range map[string]struct {
		branch string
		code   int
		want   string
	}{
		"unmerged commits":                {"feature", 400, "Branch 'feature' cannot be cleaned up"},
		"the main branch":                 {"master", 400, "Branch 'master' cannot be cleaned up"},
		"an ACTIVE agent's wrapper":       {"agent-wrapper", 400, "Branch 'agent-wrapper' cannot be cleaned up"},
		"a branch the host does not have": {"gone", 400, "Branch 'gone' cannot be cleaned up"},
		"a flag":                          {"--delete", 400, "cannot be cleaned up"},
		"no branch":                       {"", 400, "A branch is required."},
	} {
		t.Run(name, func(t *testing.T) {
			code, body := f.post(t, "/branches/cleanup?repositoryId="+repoID, f.admin, map[string]any{"branch": c.branch})
			if code != c.code || !strings.Contains(errorText(body), c.want) {
				t.Fatalf("%d %v", code, body)
			}
		})
	}
	for _, b := range []string{"feature", "master", "agent-wrapper"} {
		if !f.has(t, b) {
			t.Fatalf("%s is gone", b)
		}
	}
	code, _ := f.post(t, "/branches/cleanup?repositoryId=00000000-0000-4000-8000-000000000099", f.admin, map[string]any{"branch": "merged-work"})
	if code != http.StatusNotFound {
		t.Fatalf("an unknown repository: %d", code)
	}
}

// noFetch is a git host that still takes a push and no longer answers a fetch.
type noFetch struct {
	*bt.Bares
	down atomic.Bool
}

func (n *noFetch) FetchURL(ctx context.Context, repoID string) (string, error) {
	if n.down.Load() {
		return "", errors.New("the git host does not answer")
	}
	return n.Bares.FetchURL(ctx, repoID)
}

// A mirror that could not be refreshed does not know what was pushed since: the branch it holds as
// merged stays (qits-4380).
func TestCleanupKeepsABranchWhoseMirrorCouldNotBeRefreshed(t *testing.T) {
	f := start(t)
	host := &noFetch{Bares: f.bares}
	mirrors, err := gitmirror.New(gitmirror.Options{Root: t.TempDir(), Remotes: host, NetworkTimeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	f.server.Mirrors = mirrors
	ctx := context.Background()
	if commit, err := f.server.CanCleanup(ctx, store.Repository{RepositoryID: repoID}, "merged-work", "master"); err != nil || commit != bt.Sha(t, f.bare, "merged-work") {
		t.Fatalf("a merged branch: %q %v", commit, err)
	}
	bt.CommitOn(t, f.bare, "merged-work", "master", "late.txt", "pushed after the refresh\n")
	host.down.Store(true)
	code, body := f.post(t, "/branches/cleanup?repositoryId="+repoID, f.admin, map[string]any{"branch": "merged-work"})
	if code != http.StatusBadRequest || !f.has(t, "merged-work") {
		t.Fatalf("a branch the mirror holds stale: %d %v", code, body)
	}
}

// latePush is a git host that takes one more commit on merged-work after the check, just before the
// delete's push reaches it.
type latePush struct {
	*bt.Bares
	before int // the push of the service it goes before, from 1
	pushes int
	push   func()
}

func (l *latePush) PushURL(ctx context.Context, repoID string) (string, error) {
	if l.pushes++; l.pushes == l.before {
		l.push()
	}
	return l.Bares.PushURL(ctx, repoID)
}

// pushLate makes the service's nth push lose the race to a commit on merged-work.
func (f *fixture) pushLate(t *testing.T, nth int) {
	t.Helper()
	host := &latePush{Bares: f.bares, before: nth, push: func() {
		bt.CommitOn(t, f.bare, "merged-work", "master", "late.txt", "pushed after the check\n")
	}}
	mirrors, err := gitmirror.New(gitmirror.Options{Root: t.TempDir(), Remotes: host, NetworkTimeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	f.server.Mirrors = mirrors
}

func (f *fixture) keepsTheLateCommit(t *testing.T) {
	t.Helper()
	if !f.has(t, "merged-work") {
		t.Fatal("the branch was deleted with the commit nobody checked")
	}
	if bt.Sha(t, f.bare, "merged-work") == bt.Sha(t, f.bare, "master") {
		t.Fatal("the late commit never landed; the test proves nothing")
	}
}

// A commit pushed between the check and the delete keeps the branch (qits-4381).
func TestCleanupKeepsABranchThatMovedAfterTheCheck(t *testing.T) {
	f := start(t)
	f.pushLate(t, 1)
	code, body := f.post(t, "/branches/cleanup?repositoryId="+repoID, f.admin, map[string]any{"branch": "merged-work"})
	f.keepsTheLateCommit(t)
	if code != http.StatusBadRequest || !strings.Contains(errorText(body), "it moved after it was checked") {
		t.Fatalf("%d %v", code, body)
	}
}

func TestTheSweepReportsABranchThatMovedAfterTheCheck(t *testing.T) {
	f := start(t)
	f.pushLate(t, 1)
	code, body := f.sweep(t, f.admin, false, nil)
	f.keepsTheLateCommit(t)
	errs, _ := body["errors"].([]any)
	if code != http.StatusOK || slices.Contains(removed(body), "merged-work") || len(errs) != 1 ||
		errs[0].(map[string]any)["branch"] != "merged-work" {
		t.Fatalf("%d %v", code, body)
	}
}

// The merge is pushed already, so a source that moved is only not cleaned up: no error.
func TestAMergeStandsWhenItsSourceMovedAfterTheCheck(t *testing.T) {
	f := start(t)
	bt.CommitOn(t, f.bare, "integration", "feature", "integration.txt", "integration\n")
	f.pushLate(t, 2) // the merge's own push comes first
	code, body := f.post(t, "/branches/merge?repositoryId="+repoID, f.admin, map[string]any{"source": "merged-work", "target": "integration"})
	f.keepsTheLateCommit(t)
	if code != http.StatusOK || body["cleanedUp"] != false || body["commitHash"] == nil {
		t.Fatalf("%d %v", code, body)
	}
}

// Only ACTIVE protects: an OBSOLETE agent's wrapper branch is cleaned up.
func TestCleanupTakesAnObsoleteAgentsWrapperBranch(t *testing.T) {
	f := start(t)
	f.agent(t, "merged-work", apigen.AgentStateObsolete.String(), "DONE")
	code, body := f.post(t, "/branches/cleanup?repositoryId="+repoID, f.admin, map[string]any{"branch": "merged-work"})
	if code != http.StatusOK || f.has(t, "merged-work") {
		t.Fatalf("%d %v", code, body)
	}
}

// --- the sweep (Java GcControllerTest) ---

func (f *fixture) sweep(t *testing.T, bearer string, dryRun bool, keep []string, repos ...map[string]any) (int, map[string]any) {
	t.Helper()
	if len(repos) == 0 {
		repos = []map[string]any{{"id": repoID, "name": "test-repo", "mainBranch": "master"}}
	}
	if keep == nil {
		keep = []string{}
	}
	return f.post(t, "/gc/branches", bearer, map[string]any{"dryRun": dryRun, "repositories": repos, "keepPrefixes": keep})
}

func removed(body map[string]any) []string {
	var out []string
	list, _ := body["removed"].([]any)
	for _, e := range list {
		out = append(out, e.(map[string]any)["branch"].(string))
	}
	return out
}

func sweepOrigin(t *testing.T) *fixture {
	f := start(t)
	// The retired deploy ref: fully merged and unprotected now.
	bt.Git(t, f.bare, "branch", "-f", "environment/dev", "master")
	return f
}

func TestADryRunNamesTheMergedBranchesAndDeletesNothing(t *testing.T) {
	f := sweepOrigin(t)
	code, body := f.sweep(t, f.admin, true, nil)
	got := removed(body)
	if code != 200 || body["dryRun"] != true || !slices.Contains(got, "merged-work") || !slices.Contains(got, "environment/dev") ||
		slices.Contains(got, "feature") || slices.Contains(got, "master") {
		t.Fatalf("%d %v", code, body)
	}
	if !f.has(t, "merged-work") || !f.has(t, "environment/dev") {
		t.Fatal("a dry run deleted a branch")
	}
}

func TestARealRunRemovesEveryMergedPlainBranch(t *testing.T) {
	f := sweepOrigin(t)
	code, body := f.sweep(t, f.admin, false, nil)
	if code != 200 || !slices.Contains(removed(body), "merged-work") || len(body["errors"].([]any)) != 0 {
		t.Fatalf("%d %v", code, body)
	}
	if got := bt.Branches(t, f.bare); !slices.Equal(got, []string{"feature", "master"}) {
		t.Fatalf("survivors %v", got)
	}
	if body["repositoriesExamined"] != 1.0 || body["branchesExamined"] != 4.0 {
		t.Fatalf("counts: %v", body)
	}
	first := body["removed"].([]any)[0].(map[string]any)
	if first["repositoryName"] != "test-repo" {
		t.Fatalf("entry: %v", first)
	}
}

func TestAnActiveAgentsWrapperBranchSurvivesARealSweep(t *testing.T) {
	f := sweepOrigin(t)
	f.agent(t, "merged-work", apigen.AgentStateActive.String(), "IN_PROGRESS")
	_, body := f.sweep(t, f.admin, false, nil)
	if slices.Contains(removed(body), "merged-work") || !f.has(t, "merged-work") {
		t.Fatalf("%v", body)
	}
}

func TestAnObsoleteAgentsWrapperBranchIsStillSwept(t *testing.T) {
	f := sweepOrigin(t)
	f.agent(t, "merged-work", apigen.AgentStateObsolete.String(), "DONE")
	_, body := f.sweep(t, f.admin, false, nil)
	if !slices.Contains(removed(body), "merged-work") || f.has(t, "merged-work") {
		t.Fatalf("%v", body)
	}
}

func TestAKeptPrefixSurvivesTheSweep(t *testing.T) {
	f := sweepOrigin(t)
	_, body := f.sweep(t, f.admin, false, []string{"environment/"})
	if slices.Contains(removed(body), "environment/dev") || !f.has(t, "environment/dev") {
		t.Fatalf("%v", body)
	}
}

// qits-4245: rel/ branches belong to qits-release; a fold at main's head reads
// as merged and must survive the sweep without any keepPrefixes.
func TestAReleaseFoldBranchSurvivesARealSweep(t *testing.T) {
	f := sweepOrigin(t)
	bt.Git(t, f.bare, "branch", "-f", "rel/qx-rr-1/fold", "master")
	bt.Git(t, f.bare, "branch", "-f", "rel/qx-rr-1/auto/dependency-bump", "master")
	code, body := f.sweep(t, f.admin, false, nil)
	got := removed(body)
	if code != 200 || len(body["errors"].([]any)) != 0 || !slices.Contains(got, "merged-work") || f.has(t, "merged-work") {
		t.Fatalf("%d %v", code, body)
	}
	for _, b := range []string{"rel/qx-rr-1/fold", "rel/qx-rr-1/auto/dependency-bump"} {
		if slices.Contains(got, b) || !f.has(t, b) {
			t.Fatalf("%s: %v", b, body)
		}
	}
	_, dry := f.sweep(t, f.admin, true, nil)
	for _, b := range removed(dry) {
		if strings.HasPrefix(b, "rel/") {
			t.Fatalf("a dry run reports %s: %v", b, dry)
		}
	}
}

func TestCleanupRefusesAReleaseBranch(t *testing.T) {
	f := start(t)
	bt.Git(t, f.bare, "branch", "-f", "rel/qx-rr-1/fold", "master")
	code, body := f.post(t, "/branches/cleanup?repositoryId="+repoID, f.admin, map[string]any{"branch": "rel/qx-rr-1/fold"})
	want := "Branch 'rel/qx-rr-1/fold' cannot be cleaned up: release branches belong to qits-release, which deletes them when their request ends."
	if code != http.StatusBadRequest || errorText(body) != want || !f.has(t, "rel/qx-rr-1/fold") {
		t.Fatalf("%d %v", code, body)
	}
}

func TestACallerMayWidenTheProtectionButNeverNarrowIt(t *testing.T) {
	f := sweepOrigin(t)
	_, body := f.sweep(t, f.admin, true, []string{"merged-", "environment/"})
	if len(removed(body)) != 0 {
		t.Fatalf("%v", body)
	}
}

func TestAnUnknownRepositoryIsAnErrorEntryAndTheSweepGoesOn(t *testing.T) {
	f := sweepOrigin(t)
	_, body := f.sweep(t, f.admin, true, nil,
		map[string]any{"id": "00000000-0000-4000-8000-000000000000", "name": "gone", "mainBranch": "main"},
		map[string]any{"id": repoID, "name": "test-repo", "mainBranch": "master"})
	errs := body["errors"].([]any)
	if len(errs) != 1 || errs[0].(map[string]any)["repositoryName"] != "gone" || !slices.Contains(removed(body), "merged-work") {
		t.Fatalf("%v", body)
	}
}

// The desk may dry-run the sweep and nothing more (DeskBinding).
func TestTheDeskMayOnlyDryRunTheSweep(t *testing.T) {
	f := sweepOrigin(t)
	desk := f.idp.MintWith(t, map[string]any{"project": projectID}, api.DeskAdmin)
	code, body := f.sweep(t, desk, false, nil)
	if code != http.StatusForbidden || errorText(body) != "The delivery desk may only dry-run the branch sweep: deleting a branch is a push." {
		t.Fatalf("%d %v", code, body)
	}
	if code, _ := f.sweep(t, desk, true, nil); code != http.StatusOK || !f.has(t, "merged-work") {
		t.Fatalf("a desk's dry run: %d", code)
	}
}

// A caller that forgets dryRun is refused and deletes nothing (qits-4381).
func TestASweepWithoutDryRunIsRefusedAndDeletesNothing(t *testing.T) {
	f := sweepOrigin(t)
	repos := []any{map[string]any{"id": repoID, "name": "test-repo", "mainBranch": "master"}}
	for name, body := range map[string]any{
		"no dryRun":   map[string]any{"repositories": repos},
		"dryRun null": map[string]any{"dryRun": nil, "repositories": repos},
	} {
		code, out := f.post(t, "/gc/branches", f.admin, body)
		if !f.has(t, "merged-work") {
			t.Fatalf("%s: the sweep deleted a branch", name)
		}
		if code != http.StatusBadRequest || !strings.HasPrefix(errorText(out), "dryRun is required") {
			t.Fatalf("%s: %d %v", name, code, out)
		}
	}
	// The desk's refusal is as before.
	desk := f.idp.MintWith(t, map[string]any{"project": projectID}, api.DeskAdmin)
	if code, _ := f.post(t, "/gc/branches", desk, map[string]any{"repositories": repos}); code != http.StatusForbidden {
		t.Fatalf("a desk without dryRun: %d", code)
	}
}

func TestTheSweepRefusesBadInput(t *testing.T) {
	f := sweepOrigin(t)
	many := make([]map[string]any, 1001)
	for i := range many {
		many[i] = map[string]any{"id": repoID}
	}
	for name, body := range map[string]any{
		"no repositories":         map[string]any{"dryRun": true},
		"too many":                map[string]any{"dryRun": true, "repositories": many},
		"a path as an id":         map[string]any{"dryRun": true, "repositories": []any{map[string]any{"id": "../x"}}},
		"repositories not a list": map[string]any{"dryRun": true, "repositories": "all"},
	} {
		if code, out := f.post(t, "/gc/branches", f.admin, body); code != http.StatusBadRequest {
			t.Fatalf("%s: %d %v", name, code, out)
		}
	}
	if !f.has(t, "merged-work") {
		t.Fatal("a refused sweep deleted a branch")
	}
}

// --- a release consumed a branch (Java ReleasedBranchResolutionTest, and the
// agent half of BranchResolutionControllerTest) ---

func (f *fixture) resolve(t *testing.T, bearer, branch string) (int, map[string]any) {
	t.Helper()
	return f.post(t, "/branches/resolution?repositoryId="+repoID, bearer, map[string]any{"branch": branch,
		"target": "2026.101.120000", "commit": "0123456789abcdef0123456789abcdef01234567", "result": "released"})
}

func TestAReleasedBranchMakesTheAgentOfAClosedItemObsolete(t *testing.T) {
	f := start(t)
	id := f.agent(t, "ticket/contract-00000001-9", apigen.AgentStateActive.String(), "VERIFIED")
	pages, live := feedtest.Listen(t)
	f.server.Feed = pages
	code, body := f.resolve(t, f.admin, "ticket/contract-00000001-9")
	if code != 200 || body["resolved"] != true || len(body["agentIds"].([]any)) != 1 || body["agentIds"].([]any)[0] != id.String() {
		t.Fatalf("%d %v", code, body)
	}
	a, err := store.New(f.pool).GetAgent(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if a.State != apigen.AgentStateObsolete.String() || a.ObsoleteAt == nil || a.BranchConsumedAt == nil ||
		*a.ConsumedVersion != "2026.101.120000" || *a.ConsumedCommit != "0123456789abcdef0123456789abcdef01234567" {
		t.Fatalf("agent %+v", a)
	}
	live.Hears(id.String())
	events := f.bus.Snapshot()
	if len(events) != 1 || events[0].Name != "AgentObsolete" {
		t.Fatalf("events %+v", events)
	}
	raw, _ := json.Marshal(events[0].Payload)
	var p map[string]any
	_ = json.Unmarshal(raw, &p)
	if p["agentId"] != id.String() || p["repositoryId"] != repoID || p["branch"] != "ticket/contract-00000001-9" ||
		p["version"] != "2026.101.120000" || p["repoName"] != "invoices" || p["workQualifiedId"] != "contract-00000001-9" {
		t.Fatalf("payload %s", raw)
	}
	if f.kicks.Load() != 1 {
		t.Fatalf("%d kicks", f.kicks.Load())
	}
	// Nothing on the host moved: the release deleted the branch already.
	if !f.has(t, "merged-work") || !f.has(t, "feature") {
		t.Fatal("a resolution wrote the host")
	}
	// A second call finds no ACTIVE agent on the branch.
	if code, body := f.resolve(t, f.admin, "ticket/contract-00000001-9"); code != 200 || body["resolved"] != false {
		t.Fatalf("second call: %d %v", code, body)
	}
}

// A release of an open item's branch records the release and names nobody
// (qits-1605).
func TestAReleasedBranchOfAnOpenItemKeepsTheAgentActive(t *testing.T) {
	f := start(t)
	id := f.agent(t, "ticket/contract-00000001-9", apigen.AgentStateActive.String(), "IN_PROGRESS")
	code, body := f.resolve(t, f.admin, "ticket/contract-00000001-9")
	if code != 200 || body["resolved"] != true || len(body["agentIds"].([]any)) != 0 {
		t.Fatalf("%d %v", code, body)
	}
	a, _ := store.New(f.pool).GetAgent(context.Background(), id)
	if a.State != apigen.AgentStateActive.String() || a.BranchConsumedAt == nil {
		t.Fatalf("agent %+v", a)
	}
	if len(f.bus.Snapshot()) != 0 {
		t.Fatal("an open item's agent was announced obsolete")
	}
}

// An agent that still works stays ACTIVE with the release recorded, for the
// scheduler's pass to mark; a dropped item's does not (qits-4820).
func TestAReleasedBranchKeepsAnAgentThatStillWorksActive(t *testing.T) {
	for status, want := range map[string]string{"VERIFIED": apigen.AgentStateActive.String(), "DONE": apigen.AgentStateActive.String(), "dropped": apigen.AgentStateObsolete.String()} {
		t.Run(status, func(t *testing.T) {
			f := start(t)
			f.server.StillWorks = func(context.Context, store.AgentWorktree) bool { return true }
			id := f.agent(t, "ticket/contract-00000001-9", apigen.AgentStateActive.String(), status)
			marked := 0
			if want == apigen.AgentStateObsolete.String() {
				marked = 1
			}
			code, body := f.resolve(t, f.admin, "ticket/contract-00000001-9")
			if code != 200 || body["resolved"] != true || len(body["agentIds"].([]any)) != marked || len(f.bus.Snapshot()) != marked {
				t.Fatalf("%d %v, events %+v", code, body, f.bus.Snapshot())
			}
			a, _ := store.New(f.pool).GetAgent(context.Background(), id)
			if a.State != want || (a.ObsoleteAt != nil) != (marked == 1) || a.BranchConsumedAt == nil || f.kicks.Load() != 1 {
				t.Fatalf("agent %+v", a)
			}
		})
	}
}

// An agent that holds an open item stays ACTIVE with the release recorded, whatever its own item is; one that
// holds none does not (qits-5577).
func TestAReleasedBranchKeepsAnAgentThatHoldsAnOpenItemActive(t *testing.T) {
	for _, status := range []string{"VERIFIED", "DONE", "dropped"} {
		for name, holds := range map[string]bool{"holds one": true, "holds none": false} {
			t.Run(status+", "+name, func(t *testing.T) {
				f := start(t)
				f.server.HoldsOpenItem = func(context.Context, store.AgentWorktree) bool { return holds }
				id := f.agent(t, "ticket/contract-00000001-9", apigen.AgentStateActive.String(), status)
				want, marked := apigen.AgentStateActive.String(), 0
				if !holds {
					want, marked = apigen.AgentStateObsolete.String(), 1
				}
				code, body := f.resolve(t, f.admin, "ticket/contract-00000001-9")
				if code != 200 || body["resolved"] != true || len(body["agentIds"].([]any)) != marked || len(f.bus.Snapshot()) != marked {
					t.Fatalf("%d %v, events %+v", code, body, f.bus.Snapshot())
				}
				a, _ := store.New(f.pool).GetAgent(context.Background(), id)
				if a.State != want || (a.ObsoleteAt != nil) != (marked == 1) || a.BranchConsumedAt == nil || f.kicks.Load() != 1 {
					t.Fatalf("agent %+v", a)
				}
			})
		}
	}
}

// Its item closes while the release is recorded: nobody was asked what it holds, so the next pass marks it.
func TestAnItemThatClosesDuringTheResolutionDoesNotEndItsAgent(t *testing.T) {
	f := start(t)
	id := f.agent(t, "ticket/contract-00000001-9", apigen.AgentStateActive.String(), "IMPLEMENTING")
	f.server.StillWorks = func(ctx context.Context, a store.AgentWorktree) bool {
		if _, err := f.pool.Exec(ctx, "update agent_worktree set entity_status = 'DROPPED' where id = $1", a.ID); err != nil {
			t.Error(err)
		}
		return false
	}
	if code, body := f.resolve(t, f.admin, "ticket/contract-00000001-9"); code != 200 || len(body["agentIds"].([]any)) != 0 {
		t.Fatalf("%d %v", code, body)
	}
	if a, _ := store.New(f.pool).GetAgent(context.Background(), id); a.State != apigen.AgentStateActive.String() || a.BranchConsumedAt == nil {
		t.Fatalf("agent %+v", a)
	}
}

func TestABranchWithNoAgentAnswersFalseAndTearsNothingDown(t *testing.T) {
	f := start(t)
	code, body := f.resolve(t, f.admin, "feature")
	if code != 200 || body["resolved"] != false || len(body["agentIds"].([]any)) != 0 || f.kicks.Load() != 0 {
		t.Fatalf("%d %v", code, body)
	}
}

func TestResolutionRefusesBadInput(t *testing.T) {
	f := start(t)
	if code, body := f.resolve(t, f.admin, ""); code != 400 {
		t.Fatalf("no branch: %d %v", code, body)
	}
	if code, body := f.resolve(t, f.admin, strings.Repeat("b", 300)); code != 400 {
		t.Fatalf("a long branch: %d %v", code, body)
	}
}

// A desk resolves only within its own project; qits-system anywhere.
func TestResolutionBindsTheDesk(t *testing.T) {
	f := start(t)
	other := f.idp.MintWith(t, map[string]any{"project": "00000000-0000-4000-8000-0000000000ff"}, api.Desk)
	if code, body := f.resolve(t, other, "feature"); code != http.StatusForbidden || errorText(body) != "The delivery desk may act only within its own project." {
		t.Fatalf("another project's desk: %d %v", code, body)
	}
	own := f.idp.MintWith(t, map[string]any{"project": projectID}, api.Desk)
	if code, _ := f.resolve(t, own, "feature"); code != 200 {
		t.Fatalf("its own desk: %d", code)
	}
	f.repos.Down = true
	if code, _ := f.resolve(t, own, "feature"); code != http.StatusForbidden {
		t.Fatalf("a registry that does not answer: %d", code)
	}
	if code, _ := f.resolve(t, f.idp.Mint(t, api.System), "feature"); code != 200 {
		t.Fatalf("qits:system: %d", code)
	}
	if code, _ := f.resolve(t, f.idp.Mint(t, api.Agent), "feature"); code != http.StatusForbidden {
		t.Fatalf("an agent: %d", code)
	}
}

// A desk's dry run is a read of branch facts: it names only repositories of
// its own project, and their main branch comes from the registry, never from
// the request.
func TestTheDeskSweepsOnlyItsOwnProjectsRepositories(t *testing.T) {
	f := sweepOrigin(t)
	other := "00000000-0000-4000-8000-0000000000ee"
	f.repos.Byid[other] = lifecycle.RepositoryWithProject{ID: other, Name: "elsewhere", ProjectID: "00000000-0000-4000-8000-0000000000ff", MainBranch: "main"}
	f.bares.Register(other, bt.Origin(t, "elsewhere"))
	desk := f.idp.MintWith(t, map[string]any{"project": projectID}, api.DeskAdmin)
	for name, repos := range map[string][]map[string]any{
		"another project's":  {{"id": other, "name": "x", "mainBranch": "master"}},
		"one beside its own": {{"id": repoID}, {"id": other}},
		"an unknown one":     {{"id": "00000000-0000-4000-8000-000000000099"}},
		"a blank id":         {{"id": ""}},
	} {
		if code, body := f.sweep(t, desk, true, nil, repos...); code != http.StatusForbidden ||
			errorText(body) != "The delivery desk may act only within its own project." {
			t.Fatalf("%s: %d %v", name, code, body)
		}
	}
	// A forged main branch is ignored: master stays protected, the registry's name is answered.
	code, body := f.sweep(t, desk, true, nil, map[string]any{"id": repoID, "name": "forged", "mainBranch": "merged-work"})
	got := removed(body)
	if code != 200 || slices.Contains(got, "master") || !slices.Contains(got, "merged-work") ||
		body["removed"].([]any)[0].(map[string]any)["repositoryName"] != "invoices" {
		t.Fatalf("%d %v", code, body)
	}
	// Without the project's UUID every sweep works (qits-4950, qits-4964).
	f.repos.ProjectsDown = true
	if code, _ := f.sweep(t, desk, true, nil); code != 200 {
		t.Fatalf("a desk without the project's UUID: %d", code)
	}
	if code, body := f.sweep(t, f.admin, true, nil); code != 200 || !slices.Contains(removed(body), "merged-work") {
		t.Fatalf("an admin without the project's UUID: %d %v", code, body)
	}
	f.repos.Down = true
	if code, _ := f.sweep(t, desk, true, nil); code != http.StatusForbidden {
		t.Fatalf("a registry that does not answer: %d", code)
	}
}

// A desk resolves no repository the registry does not know.
func TestResolutionRefusesTheDeskAnUnknownRepository(t *testing.T) {
	f := start(t)
	own := f.idp.MintWith(t, map[string]any{"project": projectID}, api.Desk)
	for _, id := range []string{"00000000-0000-4000-8000-000000000099", ""} {
		code, _ := f.post(t, "/branches/resolution?repositoryId="+id, own, map[string]any{"branch": "feature"})
		if code != http.StatusForbidden {
			t.Fatalf("%q: %d", id, code)
		}
	}
}
