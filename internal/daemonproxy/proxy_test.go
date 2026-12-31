package daemonproxy_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost/daemontest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

func TestMain(m *testing.M) {
	if len(os.Args) >= 3 && os.Args[1] == tuiHelperFlag {
		os.Exit(runTUIHelper(os.Args[2:]))
	}
	testkit.Main(m)
}

// fixture is a running service with workspaces whose fake daemons are connected.
type fixture struct {
	t   *testing.T
	env *testkit.Env
	// pumped counts the bytes the fake daemons' flood sockets wrote.
	pumped atomic.Int64
	// subjects are the token subjects of the workspaces that hold one.
	subjects map[int64]string
	// tokens are the per-workspace daemon API tokens when different from the default.
	tokens map[int64]string
}

func start(t *testing.T) *fixture {
	return &fixture{t: t, env: testkit.Start(t), subjects: map[int64]string{}, tokens: map[int64]string{}}
}

// slot inserts an ACTIVE workspace; with a subject it holds a token with that subject.
func (f *fixture) slot(subject string) int64 {
	f.t.Helper()
	ctx := context.Background()
	w, err := store.New(f.env.Deps.DB).InsertSlot(ctx, store.InsertSlotParams{RepositoryID: "repo-1"})
	if err != nil {
		f.t.Fatal(err)
	}
	if subject != "" {
		f.exec(`update workspace set commissioned_token_id = 'token', commissioned_token_subject = $2 where id = $1`,
			w.ID, subject)
		f.subjects[w.ID] = subject
	}
	return w.ID
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.env.Deps.DB.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

// agent inserts an agent placed in workspace (0: none) with run state, command and token subject.
func (f *fixture) agent(workspace int64, runState, command, subject string) uuid.UUID {
	f.t.Helper()
	id := uuid.New()
	w, b := id.String(), "ticket/x"
	_, err := store.New(f.env.Deps.DB).InsertAgent(context.Background(), store.InsertAgentParams{
		ID: id, RepositoryID: "wrapper", WorkID: &w, WrapperBranch: &b,
		Harness: apigen.AgentHarnessClaude.String(), CreatedAt: time.Now(),
	})
	if err != nil {
		f.t.Fatal(err)
	}
	var ws *int64
	if workspace != 0 {
		ws = &workspace
	}
	var cmd, sub *string
	if command != "" {
		cmd = &command
	}
	if subject != "" {
		sub = &subject
	}
	f.exec(`update agent_worktree set workspace_id = $2, run_state = $3, command_id = $4,
		commissioned_token_subject = $5 where id = $1`, id, ws, runState, cmd, sub)
	return id
}

// connect connects a fake daemon for the workspace, serving the echo API. A workspace holding a
// token dials back with that token's bearer, as through the edge.
func (f *fixture) connect(id int64) *daemontest.Daemon { return f.connectWith(id, f.api(id)) }

func (f *fixture) connectWith(id int64, api http.Handler) *daemontest.Daemon {
	f.t.Helper()
	d := &daemontest.Daemon{Base: f.env.URL, WorkspaceID: strconv.FormatInt(id, 10),
		Bearer: f.env.Idp.Mint(f.t, "qits:system"), API: api}
	if sub := f.subjects[id]; sub != "" {
		d.DialBackBearer = f.env.Idp.MintSubject(f.t, sub, "qits:agent")
	}
	d.Connect(f.t)
	d.Next(f.t)
	return d
}

// api is the fake daemon's API: it echoes the request it got; a WebSocket gets its path as the
// first message and then echoes; ".../gone" refuses the upgrade; ".../flood" writes until it
// is stopped.
func (f *fixture) api(workspaceID int64) http.Handler {
	wantToken := "qits-workspace-daemon"
	if tok := f.tokens[workspaceID]; tok != "" {
		wantToken = tok
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			if strings.HasSuffix(r.URL.Path, "/gone") {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"message":"No such command"}`)
				return
			}
			if r.Header.Get("Authorization") != "Bearer "+wantToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			ws, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer ws.CloseNow()
			ctx := context.Background()
			if strings.HasSuffix(r.URL.Path, "/flood") {
				chunk := make([]byte, 64*1024)
				for {
					wctx, cancel := context.WithTimeout(ctx, 2*time.Second)
					err := ws.Write(wctx, websocket.MessageBinary, chunk)
					cancel()
					if err != nil {
						return
					}
					f.pumped.Add(int64(len(chunk)))
				}
			}
			_ = ws.Write(ctx, websocket.MessageText, []byte(r.URL.RequestURI()))
			for {
				typ, msg, err := ws.Read(ctx)
				if err != nil {
					return
				}
				if string(msg) == "bye" {
					_ = ws.Close(websocket.StatusNormalClosure, "detached")
					return
				}
				_ = ws.Write(ctx, typ, msg)
			}
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"method": r.Method, "uri": r.URL.RequestURI(), "host": r.Host,
			"auth": r.Header.Get("Authorization"), "body": string(body),
		})
	})
}

type answer struct {
	status int
	header http.Header
	body   string
	echo   map[string]string
}

func (f *fixture) do(method, path, bearer string, body string) answer {
	f.t.Helper()
	req, _ := http.NewRequest(method, f.env.URL+path, strings.NewReader(body))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	a := answer{status: res.StatusCode, header: res.Header, body: string(b)}
	_ = json.Unmarshal(b, &a.echo)
	return a
}

// message is the "message" of an error body.
func (a answer) message() string {
	var p struct{ Message string }
	_ = json.Unmarshal([]byte(a.body), &p)
	return p.Message
}

// dial opens a WebSocket through the proxy: the socket, or the status of a refusal and its body.
func (f *fixture) dial(path, bearer string) (*websocket.Conn, int, string) {
	f.t.Helper()
	h := http.Header{}
	if bearer != "" {
		h.Set("Authorization", "Bearer "+bearer)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, res, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(f.env.URL, "http")+path,
		&websocket.DialOptions{HTTPHeader: h})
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

func read(t *testing.T, ws *websocket.Conn) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, msg, err := ws.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return string(msg)
}

func (f *fixture) system() string { return f.env.Idp.Mint(f.t, "qits:system") }
