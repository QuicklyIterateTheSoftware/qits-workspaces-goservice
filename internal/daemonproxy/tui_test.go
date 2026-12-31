package daemonproxy_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/app"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/server"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

const tuiHelperFlag = "--qits-tui-helper"

// runTUIHelper runs inside the re-exec'd test binary as a real child process
// attached to the Linux PTY allocated by WS /workspaces/agent/{agentId}/tui.
func runTUIHelper(args []string) int {
	if len(args) < 1 {
		return 2
	}
	mode := args[0]
	agentID := ""
	if len(args) >= 2 {
		agentID = args[1]
	}

	switch mode {
	case "exit0":
		fmt.Printf("AGENT=%s\n", agentID)
		return 0

	case "exit2":
		fmt.Printf("BOOM=%s\n", agentID)
		return 2

	case "inspect":
		// Report session dir, permissions, env, CA bundle, token, and respond to stdin commands.
		home := os.Getenv("HOME")
		tokPath := os.Getenv("QITS_TOKEN_FILE")
		caPath := os.Getenv("SSL_CERT_FILE")
		var dirMode, tokMode, caMode uint32
		if st, err := os.Stat(home); err == nil {
			dirMode = uint32(st.Mode().Perm())
		}
		if st, err := os.Stat(tokPath); err == nil {
			tokMode = uint32(st.Mode().Perm())
		}
		if caPath != "" {
			if st, err := os.Stat(caPath); err == nil {
				caMode = uint32(st.Mode().Perm())
			}
		}
		tokBytes, _ := os.ReadFile(tokPath)
		caBytes, _ := os.ReadFile(caPath)
		envMap := map[string]string{}
		for _, entry := range os.Environ() {
			k, v, _ := strings.Cut(entry, "=")
			envMap[k] = v
		}
		info := map[string]any{
			"agent":    agentID,
			"pid":      os.Getpid(),
			"home":     home,
			"dirMode":  fmt.Sprintf("%04o", dirMode),
			"tokPath":  tokPath,
			"tokMode":  fmt.Sprintf("%04o", tokMode),
			"token":    string(tokBytes),
			"caPath":   caPath,
			"caMode":   fmt.Sprintf("%04o", caMode),
			"caHas":    strings.Contains(string(caBytes), "TEST-PLATFORM-CA"),
			"env":      envMap,
			"argv":     os.Args,
		}
		b, _ := json.Marshal(info)
		fmt.Printf("INFO:%s\n", string(b))

		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			switch line {
			case "read-token":
				t, _ := os.ReadFile(tokPath)
				fmt.Printf("TOKEN:%s:END\n", string(t))
			case "quit":
				return 0
			}
		}
		return 0

	case "pty-utf8":
		// Disable echo so raw input doesn't interleave with structured responses.
		if term, err := unix.IoctlGetTermios(0, unix.TCGETS); err == nil {
			term.Lflag &^= unix.ECHO
			_ = unix.IoctlSetTermios(0, unix.TCSETS, term)
		}
		printSize := func(prefix string) {
			ws, err := unix.IoctlGetWinsize(0, unix.TIOCGWINSZ)
			if err != nil {
				fmt.Printf("%s:err=%v\n", prefix, err)
				return
			}
			fmt.Printf("%s:%dx%d\n", prefix, ws.Col, ws.Row)
		}
		winch := make(chan os.Signal, 4)
		signal.Notify(winch, syscall.SIGWINCH)
		go func() {
			for range winch {
				printSize("WINCH")
			}
		}()
		printSize("INIT")

		// Emit multibyte UTF-8 characters split byte-by-byte across separate writes.
		splitSeq := []byte("UTF8:€🚀-ok\n")
		for _, b := range splitSeq {
			_, _ = os.Stdout.Write([]byte{b})
			time.Sleep(2 * time.Millisecond)
		}

		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			line := sc.Text()
			fmt.Printf("ECHO:%s\n", line)
			if strings.Contains(line, "quit") {
				return 0
			}
		}
		return 0

	case "hold", "stubborn":
		// Spawn a child subprocess in the same process group to verify process-group teardown.
		sub := exec.Command("/bin/sleep", "300")
		_ = sub.Start()
		subPid := 0
		if sub.Process != nil {
			subPid = sub.Process.Pid
		}
		if mode == "stubborn" {
			signal.Ignore(syscall.SIGTERM, syscall.SIGHUP)
		}
		fmt.Printf("READY:%d:%d:%s\n", os.Getpid(), subPid, os.Getenv("HOME"))
		select {}
	}
	return 0
}

type tuiFixture struct {
	*fixture
	srv            *httptest.Server
	url            string
	shutdownCancel context.CancelFunc
	tuiWait        *sync.WaitGroup
}

type tuiFixtureOpts struct {
	mode          string
	maxSessions   int
	shutdownGrace time.Duration
	trustAnchors  func() string
	withGate      bool
	domain        string
}

func startTUI(t *testing.T, opts tuiFixtureOpts) *tuiFixture {
	t.Helper()
	idp := testkit.NewIdp(t)
	db := testkit.Database(t)

	shutdownCtx, shutdownCancel := context.WithCancel(context.Background())
	t.Cleanup(shutdownCancel)

	var wg sync.WaitGroup
	d := &app.Deps{
		Config: config.Config{
			Addr:            "127.0.0.1:0",
			DBRetryDeadline: 15 * time.Second,
			DaemonAPIToken:  config.DefaultDaemonAPIToken,
			Lifecycle:       config.Lifecycle{Domain: opts.domain},
			TUI: config.TUI{
				MaxSessions:   opts.maxSessions,
				ShutdownGrace: opts.shutdownGrace,
			},
		},
		DB:           db,
		Auth:         idp.Validator(),
		Bus:          &testkit.Bus{},
		ShutdownCtx:  shutdownCtx,
		TUIWait:      &wg,
		TrustAnchors: opts.trustAnchors,
		TUICommand: func(agentID string) (string, []string) {
			return os.Args[0], []string{tuiHelperFlag, opts.mode, agentID}
		},
	}
	d.Daemons = daemonhost.New(d.DB, d.Config.DaemonAPIToken, nil)
	normalizer := &auth.Normalizer{Validator: idp.Validator(), Domain: opts.domain}
	d.TokenCheck = normalizer.Check

	var probes health.Registry
	probes.AddReadiness("database", d.DB.Ping)
	h := server.New(d, &probes)
	if opts.withGate {
		h = normalizer.Middleware(h)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(func() {
		shutdownCancel()
		srv.Close()
		wg.Wait()
	})
	env := &testkit.Env{URL: srv.URL, Deps: d, Idp: idp}
	f := &fixture{t: t, env: env, subjects: map[int64]string{}, tokens: map[int64]string{}}
	return &tuiFixture{
		fixture:        f,
		srv:            srv,
		url:            srv.URL,
		shutdownCancel: shutdownCancel,
		tuiWait:        &wg,
	}
}

func (f *tuiFixture) dialSub(path string, header http.Header, subprotocols ...string) (*websocket.Conn, int, string) {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, res, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(f.url, "http")+path,
		&websocket.DialOptions{HTTPHeader: header, Subprotocols: subprotocols})
	if err != nil {
		if res == nil {
			f.t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		return nil, res.StatusCode, string(b)
	}
	f.t.Cleanup(func() { ws.CloseNow() })
	return ws, 101, ""
}

func readUntil(t *testing.T, ws *websocket.Conn, substr string) string {
	t.Helper()
	var buf strings.Builder
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(buf.String(), substr) {
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		typ, msg, err := ws.Read(ctx)
		cancel()
		if err != nil {
			t.Fatalf("readUntil(%q) failed after %q: %v", substr, buf.String(), err)
		}
		if typ != websocket.MessageText {
			t.Fatalf("expected text frame, got %v", typ)
		}
		if !utf8.Valid(msg) {
			t.Fatalf("received invalid UTF-8 frame: %x", msg)
		}
		buf.Write(msg)
	}
	return buf.String()
}

func sendJSON(t *testing.T, ws *websocket.Conn, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := ws.Write(ctx, websocket.MessageText, b); err != nil {
		t.Fatalf("sendJSON %s: %v", string(b), err)
	}
}

func waitCloseStatus(t *testing.T, ws *websocket.Conn) (string, websocket.StatusCode) {
	t.Helper()
	var buf strings.Builder
	deadline := time.Now().Add(5 * time.Second)
	for {
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		_, msg, err := ws.Read(ctx)
		cancel()
		if err != nil {
			return buf.String(), websocket.CloseStatus(err)
		}
		buf.Write(msg)
	}
}

// WS /workspaces/agent/{agentId}/tui enforces the exact same authorization and state matrix as
// /terminal, while leaving raw /terminal untouched.
func TestTUIAuthorizationMatchesTerminal(t *testing.T) {
	f := startTUI(t, tuiFixtureOpts{mode: "exit0"})
	ws := f.slot("tok-workspace-w")
	own := f.adhocSlot("alice", "tok-workspace-a")
	f.connect(ws)
	f.connect(own)

	agent := f.agent(ws, "RUNNING", "c-1", "tok-agent")
	adhoc := f.adhocAgent(own, "fox", "tok-fox")
	stopped := f.agent(ws, "STOPPED", "c-2", "")
	queued := f.agent(0, "QUEUED", "", "")
	noCmd := f.agent(ws, "RUNNING", "", "")
	removed := f.agent(ws, "STOPPED", "", "")
	f.exec(`update agent_worktree set state = 'REMOVED' where id = $1`, removed)

	idp := f.env.Idp
	for _, c := range []struct {
		name, bearer string
		agent, adhoc int
	}{
		{"anonymous", "", 401, 401},
		{"system", f.system(), 101, 101},
		{"admin", idp.MintSubject(t, "bob", "qits:admin"), 101, 403},
		{"admin-agent", idp.MintSubject(t, "bob", "qits:admin-agent"), 101, 403},
		{"adhoc leader", idp.MintSubject(t, "alice", "qits:admin"), 101, 101},
		{"delegate of leader", idp.MintWith(t, map[string]any{"sub": "alice", "act": map[string]any{"sub": "svc"}}, "qits:admin"), 101, 403},
		{"agent itself", idp.MintSubject(t, "tok-agent", "qits:agent"), 101, 403},
		{"adhoc agent itself", idp.MintSubject(t, "tok-fox", "qits:agent"), 403, 101},
		{"desk", idp.MintSubject(t, "desk", "qits:desk", "qits:agent"), 403, 403},
		{"desk-admin", idp.Mint(t, "qits:desk-admin"), 403, 403},
		{"ci-run", idp.Mint(t, "qits:ci-run"), 403, 403},
	} {
		for id, want := range map[uuid.UUID]int{agent: c.agent, adhoc: c.adhoc} {
			t.Run(c.name+"/"+id.String(), func(t *testing.T) {
				path := fmt.Sprintf("/workspaces/agent/%s/tui", id)
				conn, status, body := f.dial(path, c.bearer)
				if status != want {
					t.Fatalf("tui status = %d %q, want %d", status, body, want)
				}
				if conn != nil {
					out, code := waitCloseStatus(t, conn)
					if !strings.Contains(out, "AGENT="+id.String()) {
						t.Errorf("tui output %q missing agent id", out)
					}
					if code != websocket.StatusNormalClosure {
						t.Errorf("clean exit close code = %v, want 1000", code)
					}
				}
			})
		}
	}

	// Non-upgrade GET is 404.
	if a := f.do("GET", fmt.Sprintf("/workspaces/agent/%s/tui", agent), f.system(), ""); a.status != 404 || a.message() != "No such agent route" {
		t.Errorf("non-upgrade GET tui: %d %s", a.status, a.body)
	}
	// State checks match terminal.
	for name, id := range map[string]uuid.UUID{"stopped": stopped, "queued": queued, "no-command": noCmd} {
		if _, status, _ := f.dial(fmt.Sprintf("/workspaces/agent/%s/tui", id), f.system()); status != 409 {
			t.Errorf("%s tui: status %d, want 409", name, status)
		}
	}
	for name, id := range map[string]uuid.UUID{"removed": removed, "unknown": uuid.New()} {
		if _, status, _ := f.dial(fmt.Sprintf("/workspaces/agent/%s/tui", id), f.system()); status != 404 {
			t.Errorf("%s tui: status %d, want 404", name, status)
		}
	}
	// Raw /terminal still forwards directly to the workspace daemon.
	termConn, status, body := f.dial(fmt.Sprintf("/workspaces/agent/%s/terminal", agent), f.system())
	if termConn == nil {
		t.Fatalf("raw terminal broken: %d %s", status, body)
	}
	wantURI := fmt.Sprintf("/workspaces/container/%d/terminal/commands/c-1", ws)
	if got := read(t, termConn); got != wantURI {
		t.Errorf("raw terminal saw %q, want %q", got, wantURI)
	}
}

// Browser WebSocket upgrade with Sec-WebSocket-Protocol: qits.bearer, <jwt> passes the
// Normalizer gate, negotiates qits.bearer, and writes the verified JWT to QITS_TOKEN_FILE.
func TestTUIBearerSubprotocolHandshake(t *testing.T) {
	f := startTUI(t, tuiFixtureOpts{
		mode:     "inspect",
		withGate: true,
		domain:   "example.test",
	})
	ws := f.slot("")
	agent := f.agent(ws, "RUNNING", "c-1", "")
	person := f.env.Idp.MintSubject(t, "alice", "qits:admin")
	path := fmt.Sprintf("/workspaces/agent/%s/tui", agent)

	// Foreign origin rejected by Normalizer.
	if _, status, _ := f.dialSub(path, http.Header{"Origin": {"https://evil.example"}}, auth.WebSocketBearerMarker, person); status != 403 {
		t.Fatalf("foreign origin: status %d, want 403", status)
	}

	// Platform origin succeeds and selects qits.bearer.
	conn, status, body := f.dialSub(path, http.Header{"Origin": {"https://landing.qits.example.test"}}, auth.WebSocketBearerMarker, person)
	if conn == nil {
		t.Fatalf("platform origin handshake failed: %d %s", status, body)
	}
	if got := conn.Subprotocol(); got != auth.WebSocketBearerMarker {
		t.Fatalf("selected subprotocol = %q, want %q", got, auth.WebSocketBearerMarker)
	}
	out := readUntil(t, conn, "\n")
	if !strings.Contains(out, `"token":"`+person+`"`) {
		t.Fatalf("QITS_TOKEN_FILE did not receive verified viewer JWT: %s", out)
	}
	sendJSON(t, conn, map[string]any{"type": "data", "data": "quit\n"})
	_, code := waitCloseStatus(t, conn)
	if code != websocket.StatusNormalClosure {
		t.Fatalf("close code = %v, want 1000", code)
	}
}

// Per-session temp dir isolation (0700/0600), clean environment (no service secrets),
// CA bundle injection, and same-subject token refresh (rejecting mismatched/invalid tokens).
func TestTUITokenIsolationAndRefresh(t *testing.T) {
	t.Setenv("QITS_RESOURCE_DB_URL", "postgres://user:supersecret@db:5432/ws")
	t.Setenv("QITS_RESOURCE_IDP_CLIENT_SECRET", "top-secret-client-pw")
	t.Setenv("QITS_WORKSPACE_DAEMON_API_TOKEN", "daemon-secret")
	t.Setenv("QITS_TOKEN", "must-not-inherit-service-token")
	t.Setenv("QITS_PROJECTS_URL", "https://projects.override.test")
	t.Setenv("QITS_BAD_URL", "https://user:pass@evil.test")

	f := startTUI(t, tuiFixtureOpts{
		mode:   "inspect",
		domain: "example.test",
		trustAnchors: func() string {
			return "-----BEGIN CERTIFICATE-----\nTEST-PLATFORM-CA\n-----END CERTIFICATE-----"
		},
	})
	ws := f.slot("")
	agent := f.agent(ws, "RUNNING", "c-1", "")

	tok1 := f.env.Idp.MintSubject(t, "alice", "qits:admin")
	tok2Same := f.env.Idp.MintWith(t, map[string]any{"sub": "alice", "jti": "refreshed-2"}, "qits:admin")
	tokOther := f.env.Idp.MintSubject(t, "bob", "qits:admin")

	conn, status, body := f.dial(fmt.Sprintf("/workspaces/agent/%s/tui", agent), tok1)
	if conn == nil {
		t.Fatalf("dial: %d %s", status, body)
	}

	line := readUntil(t, conn, "\n")
	rawJSON := strings.TrimSpace(strings.TrimPrefix(line, "INFO:"))
	// Strip any leading control chars / CR from PTY line discipline.
	if idx := strings.Index(line, "INFO:"); idx >= 0 {
		rawJSON = strings.TrimSpace(line[idx+len("INFO:"):])
		if nl := strings.IndexAny(rawJSON, "\r\n"); nl >= 0 {
			rawJSON = rawJSON[:nl]
		}
	}
	var info struct {
		Home    string            `json:"home"`
		DirMode string            `json:"dirMode"`
		TokPath string            `json:"tokPath"`
		TokMode string            `json:"tokMode"`
		Token   string            `json:"token"`
		CAPath  string            `json:"caPath"`
		CAMode  string            `json:"caMode"`
		CAHas   bool              `json:"caHas"`
		Env     map[string]string `json:"env"`
		Argv    []string          `json:"argv"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &info); err != nil {
		t.Fatalf("parse INFO %q: %v", rawJSON, err)
	}

	if info.DirMode != "0700" {
		t.Errorf("session dir mode = %s, want 0700", info.DirMode)
	}
	if info.TokMode != "0600" {
		t.Errorf("token file mode = %s, want 0600", info.TokMode)
	}
	if filepath.Dir(info.TokPath) != info.Home {
		t.Errorf("token file %q not inside session dir %q", info.TokPath, info.Home)
	}
	if info.Token != tok1 {
		t.Errorf("initial token file mismatch")
	}
	if !info.CAHas || info.CAMode != "0600" || filepath.Dir(info.CAPath) != info.Home {
		t.Errorf("CA bundle invalid: path=%q mode=%q has=%v", info.CAPath, info.CAMode, info.CAHas)
	}
	// Verify isolated XDG / HOME and clean env.
	for _, k := range []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "TMPDIR"} {
		if !strings.HasPrefix(info.Env[k], info.Home+"/") {
			t.Errorf("%s=%q not inside session dir %q", k, info.Env[k], info.Home)
		}
	}
	if info.Env["QITS_DOMAIN"] != "example.test" || info.Env["TERM"] != "xterm-256color" ||
		info.Env["COLORTERM"] != "truecolor" || info.Env["LANG"] != "C.UTF-8" {
		t.Errorf("unexpected terminal/domain env: %v", info.Env)
	}
	if info.Env["QITS_PROJECTS_URL"] != "https://projects.override.test" {
		t.Errorf("QITS_PROJECTS_URL not forwarded: %q", info.Env["QITS_PROJECTS_URL"])
	}
	for _, forbidden := range []string{
		"QITS_TOKEN",
		"QITS_RESOURCE_DB_URL",
		"QITS_RESOURCE_IDP_CLIENT_SECRET",
		"QITS_WORKSPACE_DAEMON_API_TOKEN",
		"QITS_BAD_URL",
	} {
		if v, ok := info.Env[forbidden]; ok {
			t.Errorf("secret/forbidden env %s leaked into child: %q", forbidden, v)
		}
	}
	for _, arg := range info.Argv {
		if strings.Contains(arg, tok1) {
			t.Errorf("JWT leaked into argv: %q", arg)
		}
	}

	// Mismatched subject refresh MUST be rejected.
	sendJSON(t, conn, map[string]any{"type": "token", "token": tokOther})
	sendJSON(t, conn, map[string]any{"type": "token", "token": "forged.jwt.value"})
	sendJSON(t, conn, map[string]any{"type": "token", "token": "Basic dXNlcjpwYXNz"})
	sendJSON(t, conn, map[string]any{"type": "data", "data": "read-token\n"})
	got := readUntil(t, conn, ":END")
	if !strings.Contains(got, "TOKEN:"+tok1+":END") {
		t.Fatalf("rejected token refresh modified QITS_TOKEN_FILE: %q", got)
	}

	// Same-subject valid refresh MUST atomically update QITS_TOKEN_FILE.
	sendJSON(t, conn, map[string]any{"type": "token", "token": tok2Same})
	sendJSON(t, conn, map[string]any{"type": "data", "data": "read-token\n"})
	got = readUntil(t, conn, ":END")
	if !strings.Contains(got, "TOKEN:"+tok2Same+":END") {
		t.Fatalf("same-subject refresh did not update QITS_TOKEN_FILE: %q", got)
	}

	// Exit cleanly and verify temp dir is removed.
	sendJSON(t, conn, map[string]any{"type": "data", "data": "quit\n"})
	_, code := waitCloseStatus(t, conn)
	if code != websocket.StatusNormalClosure {
		t.Fatalf("close code = %v, want 1000", code)
	}
	f.tuiWait.Wait()
	if _, err := os.Stat(info.Home); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("session temp dir %q not removed after exit: err=%v", info.Home, err)
	}
}

// PTY initial size, dynamic resize via TIOCSWINSZ/SIGWINCH, JSON data + binary input frames,
// and UTF-8 rune-boundary framing across split multibyte writes.
func TestTUIPTYResizeInputAndUTF8Framing(t *testing.T) {
	f := startTUI(t, tuiFixtureOpts{mode: "pty-utf8"})
	ws := f.slot("")
	agent := f.agent(ws, "RUNNING", "c-1", "")

	conn, status, body := f.dial(fmt.Sprintf("/workspaces/agent/%s/tui?cols=120&rows=42", agent), f.system())
	if conn == nil {
		t.Fatalf("dial: %d %s", status, body)
	}

	out := readUntil(t, conn, "UTF8:€🚀-ok")
	if !strings.Contains(out, "INIT:120x42") {
		t.Errorf("initial PTY size missing INIT:120x42 in %q", out)
	}

	// Dynamic resize delivers SIGWINCH with new winsize.
	sendJSON(t, conn, map[string]any{"type": "resize", "cols": 88, "rows": 25})
	out = readUntil(t, conn, "WINCH:88x25")
	if !strings.Contains(out, "WINCH:88x25") {
		t.Errorf("resize did not reach PTY: %q", out)
	}

	// JSON text data frame and raw binary input frame both reach child stdin.
	sendJSON(t, conn, map[string]any{"type": "data", "data": "hello-json\n"})
	out = readUntil(t, conn, "ECHO:hello-json")
	if !strings.Contains(out, "ECHO:hello-json") {
		t.Errorf("JSON data input missing: %q", out)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	err := conn.Write(ctx, websocket.MessageBinary, []byte("hello-bin\n"))
	cancel()
	if err != nil {
		t.Fatalf("binary write: %v", err)
	}
	out = readUntil(t, conn, "ECHO:hello-bin")
	if !strings.Contains(out, "ECHO:hello-bin") {
		t.Errorf("binary input missing: %q", out)
	}

	sendJSON(t, conn, map[string]any{"type": "data", "data": "quit\n"})
	_, code := waitCloseStatus(t, conn)
	if code != websocket.StatusNormalClosure {
		t.Errorf("close code = %v, want 1000", code)
	}
}

// Non-zero exit closes WS abnormally (not 1000) so ReconnectingSocket can retry.
func TestTUINonZeroExitClosesAbnormally(t *testing.T) {
	f := startTUI(t, tuiFixtureOpts{mode: "exit2"})
	ws := f.slot("")
	agent := f.agent(ws, "RUNNING", "c-1", "")

	conn, status, body := f.dial(fmt.Sprintf("/workspaces/agent/%s/tui", agent), f.system())
	if conn == nil {
		t.Fatalf("dial: %d %s", status, body)
	}
	out, code := waitCloseStatus(t, conn)
	if !strings.Contains(out, "BOOM="+agent.String()) {
		t.Errorf("expected child output before close, got %q", out)
	}
	if code == websocket.StatusNormalClosure {
		t.Errorf("non-zero exit closed with 1000; want abnormal code")
	}
}

// Disconnecting the browser or shutting down the server kills the entire child process group
// (including stubborn children that ignore SIGTERM via SIGKILL escalation), reaps zombies,
// and deletes the per-session temp directory.
func TestTUITeardownKillsProcessGroupAndCleansTempDir(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mode     string
		shutdown bool
	}{
		{"browser disconnect SIGTERM", "hold", false},
		{"browser disconnect SIGKILL escalation", "stubborn", false},
		{"server shutdown", "hold", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := startTUI(t, tuiFixtureOpts{
				mode:          tc.mode,
				shutdownGrace: 150 * time.Millisecond,
			})
			ws := f.slot("")
			agent := f.agent(ws, "RUNNING", "c-1", "")

			conn, status, body := f.dial(fmt.Sprintf("/workspaces/agent/%s/tui", agent), f.system())
			if conn == nil {
				t.Fatalf("dial: %d %s", status, body)
			}
			line := readUntil(t, conn, "\n")
			idx := strings.Index(line, "READY:")
			if idx < 0 {
				t.Fatalf("missing READY line: %q", line)
			}
			parts := strings.SplitN(strings.TrimSpace(line[idx+len("READY:"):]), ":", 3)
			if len(parts) != 3 {
				t.Fatalf("bad READY payload: %q", line)
			}
			var pid, subPid int
			fmt.Sscanf(parts[0], "%d", &pid)
			fmt.Sscanf(parts[1], "%d", &subPid)
			sessionDir := strings.TrimSpace(parts[2])
			if pid <= 0 || subPid <= 0 || sessionDir == "" {
				t.Fatalf("invalid READY values: pid=%d subPid=%d dir=%q", pid, subPid, sessionDir)
			}

			if tc.shutdown {
				f.shutdownCancel()
				_, code := waitCloseStatus(t, conn)
				if code != websocket.StatusGoingAway {
					t.Errorf("shutdown close code = %v, want 1001", code)
				}
			} else {
				_ = conn.Close(websocket.StatusNormalClosure, "bye")
			}

			f.tuiWait.Wait()

			if _, err := os.Stat(sessionDir); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("session dir %q still exists after teardown: err=%v", sessionDir, err)
			}
			// Neither the child nor its process-group subprocess may remain alive.
			for label, p := range map[string]int{"child": pid, "subprocess": subPid} {
				deadline := time.Now().Add(2 * time.Second)
				for time.Now().Before(deadline) {
					if err := syscall.Kill(p, 0); errors.Is(err, syscall.ESRCH) {
						break
					}
					time.Sleep(20 * time.Millisecond)
				}
				if err := syscall.Kill(p, 0); !errors.Is(err, syscall.ESRCH) {
					t.Errorf("%s pid %d still alive after teardown: err=%v", label, p, err)
				}
			}
		})
	}
}

// Concurrent web TUI sessions are capped to protect the service's memory ceiling, and slots are
// released cleanly when a session closes.
func TestTUIConcurrencyCap(t *testing.T) {
	f := startTUI(t, tuiFixtureOpts{
		mode:          "hold",
		maxSessions:   2,
		shutdownGrace: 150 * time.Millisecond,
	})
	ws := f.slot("")
	agent := f.agent(ws, "RUNNING", "c-1", "")
	path := fmt.Sprintf("/workspaces/agent/%s/tui", agent)

	c1, status, body := f.dial(path, f.system())
	if c1 == nil {
		t.Fatalf("session 1: %d %s", status, body)
	}
	readUntil(t, c1, "READY:")

	c2, status, body := f.dial(path, f.system())
	if c2 == nil {
		t.Fatalf("session 2: %d %s", status, body)
	}
	readUntil(t, c2, "READY:")

	// 3rd concurrent session is refused with 503.
	if _, status, body := f.dial(path, f.system()); status != http.StatusServiceUnavailable {
		t.Fatalf("session 3: status = %d %q, want 503", status, body)
	}

	// Closing session 1 frees a slot for session 3.
	_ = c1.Close(websocket.StatusNormalClosure, "done")
	deadline := time.Now().Add(3 * time.Second)
	var c3 *websocket.Conn
	for time.Now().Before(deadline) {
		var s int
		c3, s, _ = f.dial(path, f.system())
		if c3 != nil {
			break
		}
		if s != http.StatusServiceUnavailable {
			t.Fatalf("unexpected retry status %d", s)
		}
		time.Sleep(25 * time.Millisecond)
	}
	if c3 == nil {
		t.Fatal("slot was not released after closing session 1")
	}
	readUntil(t, c3, "READY:")

	_ = c2.Close(websocket.StatusNormalClosure, "done")
	_ = c3.Close(websocket.StatusNormalClosure, "done")
	f.tuiWait.Wait()
}
