package gitmirror

import (
	"context"
	"errors"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// The git host over real HTTP: git http-backend behind a handler that wants
// the bearer, as qits-githost does. Java's suite has only file remotes; these
// prove the part Java cannot: how the bearer travels.

const secret = "s3cret-bearer-value"

type httpHost struct {
	url string
	mu  sync.Mutex
	// what the host saw: one entry per request
	auths, causes []string
}

func (h *httpHost) seen() (auths, causes []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.auths...), append([]string(nil), h.causes...)
}

// newHTTPHost serves <root>/qits/origin.git at /git/qits/origin.git.
func newHTTPHost(t *testing.T) (*httpHost, string) {
	t.Helper()
	root := t.TempDir()
	bare := newBare(t, filepath.Join(root, "qits"), "origin")
	git(t, bare, "config", "http.receivepack", "true")
	execPath := strings.TrimSpace(git(t, root, "--exec-path"))
	backend := &cgi.Handler{
		Path: filepath.Join(execPath, "git-http-backend"),
		Root: "/git",
		Env:  []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_GLOBAL=/dev/null"},
	}
	h := &httpHost{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.auths = append(h.auths, r.Header.Get("Authorization"))
		h.causes = append(h.causes, r.Header.Get("X-Qits-Causation-Id"))
		h.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+secret {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	h.url = srv.URL
	return h, bare
}

func hostRemotes(base, token string) HostRemotes {
	h := HostRemotes{BaseURL: base, Lookup: lookupOne(repoID, "qits", "origin.git")}
	if token != "" {
		h.Tokens = staticTokens{token: token}
	}
	return h
}

// recordArgv puts a git first on PATH that writes its arguments to a file
// and then runs the real git.
func recordArgv(t *testing.T) string {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "argv.log")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '" + log + "'\nexec '" + real + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

func TestOverHTTPTheBearerIsAHeaderAndNeverAnArgument(t *testing.T) {
	ctx := context.Background()
	argvLog := recordArgv(t)
	host, bare := newHTTPHost(t)
	cause := randomUUID()
	mirrors := newMirrors(t, hostRemotes(host.url, secret), 0, func(context.Context) string { return cause })
	m := must(mirrors.Of(repoID))

	ok(t, m.RefreshNow(ctx)) // clone
	ok(t, m.RefreshNow(ctx)) // fetch
	if must(m.RemoteBranchSha(ctx, "main")) != refIn(t, bare, "main") {
		t.Fatal("ls-remote over HTTP gave the wrong sha")
	}
	pushed := must(m.CreateBranch(ctx, "over-http", "main"))
	if !pushed.Accepted {
		t.Fatal(pushed.Output)
	}
	if refIn(t, bare, "over-http") != refIn(t, bare, "main") {
		t.Fatal("the push did not land")
	}

	auths, causes := host.seen()
	if len(auths) == 0 {
		t.Fatal("the host saw no request")
	}
	for _, a := range auths {
		if a != "Bearer "+secret {
			t.Fatalf("a request came without the bearer: %q", a)
		}
	}
	if !contains(causes, cause) {
		t.Fatalf("the push did not carry its cause: %q", causes)
	}
	argv, err := os.ReadFile(argvLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(argv), "push --porcelain") {
		t.Fatalf("the argv log missed the push:\n%s", argv)
	}
	if strings.Contains(string(argv), secret) {
		t.Fatalf("the bearer is in argv:\n%s", argv)
	}
}

// The URL is the platform's own, so this is the second line of defence (qits-5078): a git host
// that redirects does not send the call, let alone the bearer, elsewhere.
func TestARedirectIsNotFollowed(t *testing.T) {
	ctx := context.Background()
	host, _ := newHTTPHost(t)
	redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, host.url+r.URL.RequestURI(), http.StatusFound)
	}))
	t.Cleanup(redirecting.Close)
	m := must(newMirrors(t, hostRemotes(redirecting.URL, secret), 0, nil).Of(repoID))
	if err := m.RefreshNow(ctx); err == nil {
		t.Error("the clone followed a redirect")
	}
	if _, err := m.RemoteBranches(ctx); err == nil {
		t.Error("ls-remote followed a redirect")
	}
	if auths, _ := host.seen(); len(auths) != 0 {
		t.Fatalf("the other host saw %d requests", len(auths))
	}
}

func TestTheBearerIsBoundToTheGitHost(t *testing.T) {
	host, _ := newHTTPHost(t)
	other := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(other.Close)
	m := must(newMirrors(t, hostRemotes(other.URL, secret), 0, nil).Of(repoID))
	// git is told to go elsewhere behind the mirror's back.
	if _, err := m.wire(context.Background(), "x", "", "-c", "url."+host.url+"/.insteadOf=git-host:",
		"ls-remote", "git-host:git/qits/origin.git", other.URL+"/"); err != nil {
		t.Fatal(err)
	}
	auths, _ := host.seen()
	if len(auths) == 0 {
		t.Fatal("the other host saw no request")
	}
	for _, a := range auths {
		if a != "" {
			t.Fatal("the other host got the bearer")
		}
	}
}

func TestARefusedBearerFailsWithoutNamingIt(t *testing.T) {
	host, _ := newHTTPHost(t)
	const wrong = "wrong-bearer-value"
	m := must(newMirrors(t, hostRemotes(host.url, wrong), 0, nil).Of(repoID))
	err := m.RefreshNow(context.Background())
	var mirrorErr *Error
	if !errors.As(err, &mirrorErr) {
		t.Fatalf("got %v", err)
	}
	if strings.Contains(err.Error(), wrong) {
		t.Fatalf("the error names the bearer: %v", err)
	}
	_, err = m.RemoteBranches(context.Background())
	if err == nil || strings.Contains(err.Error(), wrong) {
		t.Fatalf("got %v", err)
	}
}

func TestWithNoBearerNoRequestIsMade(t *testing.T) {
	host, _ := newHTTPHost(t)
	m := must(newMirrors(t, hostRemotes(host.url, ""), 0, nil).Of(repoID))
	err := m.RefreshNow(context.Background())
	if err == nil || !strings.Contains(err.Error(), "No machine bearer is available for qits-githost") {
		t.Fatalf("got %v", err)
	}
	if _, err := m.RemoteBranches(context.Background()); err == nil {
		t.Fatal("ls-remote went without a bearer")
	}
	if _, err := m.Push(context.Background(), Push(DeleteBranch("feature", strings.Repeat("a", 40)))); err == nil {
		t.Fatal("a push went without a bearer")
	}
	if auths, _ := host.seen(); len(auths) != 0 {
		t.Fatalf("the host saw %d requests", len(auths))
	}
}

// A host that takes the connection and says nothing must not hold a request
// for ever: the network timeout covers the whole call.
func TestASilentHostIsATimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	m, err := New(Options{
		Root:           t.TempDir(),
		Remotes:        hostRemotes(srv.URL, secret),
		NetworkTimeout: 500 * time.Millisecond,
	})
	ok(t, err)
	mirror := must(m.Of(repoID))
	start := time.Now()
	_, err = mirror.RemoteBranches(context.Background())
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("got %v", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("the error names the bearer: %v", err)
	}
	if took := time.Since(start); took > 6*time.Second {
		t.Fatalf("took %s", took)
	}
}

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}
