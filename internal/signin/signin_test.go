package signin_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/egress"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/signin"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type fakeEgress struct {
	mu           sync.Mutex
	claudeStatus egress.ClaudeStatus
	agyStatus    egress.AgyStatus
	putClaude    []string
	putAgy       []string
	putStarted   chan struct{}
	putRelease   <-chan struct{}
	putErr       error
}

func (f *fakeEgress) waitPutGate(ctx context.Context) error {
	if f.putStarted != nil {
		select {
		case f.putStarted <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if f.putRelease != nil {
		select {
		case <-f.putRelease:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (f *fakeEgress) ClaudeCredential(context.Context) (egress.ClaudeStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.claudeStatus, nil
}
func (f *fakeEgress) AgyCredential(context.Context) (egress.AgyStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.agyStatus, nil
}
func (f *fakeEgress) PutClaudeCredential(ctx context.Context, body json.RawMessage) error {
	if err := f.waitPutGate(ctx); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.putErr != nil {
		return f.putErr
	}
	f.putClaude = append(f.putClaude, string(body))
	return nil
}
func (f *fakeEgress) PutAgyCredential(ctx context.Context, body json.RawMessage) error {
	if err := f.waitPutGate(ctx); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.putErr != nil {
		return f.putErr
	}
	f.putAgy = append(f.putAgy, string(body))
	return nil
}

type fakeContainers struct {
	mu       sync.Mutex
	nodes    []nodescontrol.Node
	res      []nodescontrol.Resources
	listed   []nodescontrol.Container
	lastID   string
	lastReq  nodescontrol.Request
	givenUp  []string
	putCalls int
}

func newFakeContainers() *fakeContainers {
	now := time.Now().UTC()
	return &fakeContainers{
		nodes: []nodescontrol.Node{{
			ID:            "node-1",
			Target:        "lab-1",
			LastContactAt: &now,
			Capabilities:  nodescontrol.Capabilities{Docker: true},
		}},
		res: []nodescontrol.Resources{{
			NodeID:          "node-1",
			Target:          "lab-1",
			State:           "up",
			ContainerMemory: &nodescontrol.ContainerMemory{FreeBytes: 4 << 30},
		}},
	}
}

func (f *fakeContainers) ListNodes(context.Context) ([]nodescontrol.Node, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.nodes, nil
}
func (f *fakeContainers) ListResources(context.Context) ([]nodescontrol.Resources, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.res, nil
}
func (f *fakeContainers) ListContainers(context.Context, string) ([]nodescontrol.Container, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listed, nil
}
func (f *fakeContainers) PutContainer(_ context.Context, id string, req nodescontrol.Request) (nodescontrol.Container, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastID = id
	f.lastReq = req
	f.putCalls++
	return nodescontrol.Container{ID: id, Consumer: req.Consumer, Reference: &req.Reference}, true, nil
}
func (f *fakeContainers) GetContainer(_ context.Context, id string) (nodescontrol.Container, bool, error) {
	return nodescontrol.Container{ID: id}, true, nil
}
func (f *fakeContainers) GiveUpContainer(_ context.Context, id string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.givenUp = append(f.givenUp, id)
	return true, nil
}
func (f *fakeContainers) waitGivenUp(t *testing.T, id string) {
	t.Helper()
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		f.mu.Lock()
		for _, g := range f.givenUp {
			if g == id {
				f.mu.Unlock()
				return
			}
		}
		f.mu.Unlock()
	}
	t.Fatalf("container %s was not given up", id)
}

func newHarness(t *testing.T) (*signin.Service, *fakeEgress, *fakeContainers, *httptest.Server, *syncBuffer) {
	t.Helper()
	eg := &fakeEgress{}
	nc := newFakeContainers()
	logBuf := &syncBuffer{}
	svc := &signin.Service{
		Egress:       eg,
		Containers:   nc,
		Domain:       "example.test",
		Image:        "registry.qits.example.test/qits/workspace:2026.1230.90033",
		TrustAnchors: func() string { return "PEM-ANCHOR" },
		Log:          slog.New(slog.NewJSONHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	mux := http.NewServeMux()
	mux.HandleFunc(signin.SocketPath, svc.ServeSocket)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	svc.SignInURLBase = "ws" + strings.TrimPrefix(srv.URL, "http") + "/workspaces/sign-in/"
	return svc, eg, nc, srv, logBuf
}

func TestFullSignInFlowAndZeroLeak(t *testing.T) {
	svc, eg, nc, _, logBuf := newHarness(t)
	ctx := context.Background()

	// Gate PUT with channels to deterministically verify continuous WS read pump answers daemon pings during PUT.
	putRelease := make(chan struct{})
	var releaseOnce sync.Once
	releasePut := func() { releaseOnce.Do(func() { close(putRelease) }) }
	defer releasePut()
	eg.putStarted = make(chan struct{}, 1)
	eg.putRelease = putRelease

	st, err := svc.Start(ctx, "claude")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if st.State != apigen.SignInStateStarting {
		t.Fatalf("state: %s", st.State)
	}

	// Second start for same harness -> ErrSignInRunning (409 SIGN_IN_RUNNING).
	if _, err := svc.Start(ctx, "claude"); !errors.Is(err, signin.ErrSignInRunning) {
		t.Fatalf("expected ErrSignInRunning, got %v", err)
	}

	// Verify container request contract.
	nc.mu.Lock()
	req := nc.lastReq
	contID := nc.lastID
	nc.mu.Unlock()
	if req.Consumer != "qits-workspaces" || req.MemoryMb != 1024 || req.User != "1000" || !req.Init ||
		req.Restart == nil || req.Restart.Policy != "no" ||
		req.Environment["QITS_AGENT_DAEMON_MODE"] != "sign-in" || req.Environment["QITS_SIGN_IN_HARNESS"] != "claude" ||
		req.Environment["QITS_EGRESS"] != "off" || req.Secrets["QITS_TRUST_ANCHORS"] != "PEM-ANCHOR" {
		t.Fatalf("unexpected container request: %+v", req)
	}
	token := req.Secrets["QITS_SIGN_IN_TOKEN"]
	if token == "" {
		t.Fatal("missing QITS_SIGN_IN_TOKEN secret")
	}
	wsURL := req.Environment["QITS_SIGN_IN_URL"]

	// Wrong token returns 401 and does NOT consume the token.
	_, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer wrong-token"}},
	})
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrong token, got resp=%v err=%v", resp, err)
	}

	// Unknown signInId returns 404 (4xx, never 502/503/504).
	_, resp, err = websocket.Dial(ctx, svc.SignInURLBase+"unknown-id", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + token}},
	})
	if err == nil || resp == nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown id, got resp=%v err=%v", resp, err)
	}

	// Valid token connects and consumes the single-use token.
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + token}},
	})
	if err != nil {
		t.Fatalf("valid dial failed: %v", err)
	}
	defer conn.CloseNow()

	// Second dial with same token returns 410 Gone (4xx).
	_, resp, err = websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + token}},
	})
	if err == nil || resp == nil || resp.StatusCode != http.StatusGone {
		t.Fatalf("expected 410 for reused token, got resp=%v err=%v", resp, err)
	}

	// Send STARTING and AWAITING_CODE with marker URL.
	urlMarker := "https://vendor.example.test/oauth?state=URL_MARKER_999"
	_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"progress","state":"STARTING","detail":"Starting"}`))
	_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"progress","state":"AWAITING_CODE","url":"`+urlMarker+`"}`))

	// Wait until state is AWAITING_CODE.
	awaiting := false
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		cur, _ := svc.Get(st.SignInID)
		if cur.State == apigen.SignInStateAwaitingCode {
			if cur.URL == nil || *cur.URL != urlMarker {
				t.Fatalf("unexpected url: %v", cur.URL)
			}
			awaiting = true
			break
		}
	}
	if !awaiting {
		cur, _ := svc.Get(st.SignInID)
		t.Fatalf("timed out waiting for AWAITING_CODE, last state=%+v", cur)
	}

	// Submit invalid codes -> 400 (ErrInvalidCode) without leaking code in error.
	badCodeMarker := "BAD_CODE_MARKER_777\nsecond-line"
	if _, err := svc.SubmitCode(ctx, st.SignInID, badCodeMarker); !errors.Is(err, signin.ErrInvalidCode) || strings.Contains(err.Error(), "BAD_CODE_MARKER") {
		t.Fatalf("unexpected bad code error: %v", err)
	}
	if _, err := svc.SubmitCode(ctx, st.SignInID, "   "); !errors.Is(err, signin.ErrInvalidCode) {
		t.Fatalf("expected ErrInvalidCode for blank")
	}
	if _, err := svc.SubmitCode(ctx, st.SignInID, strings.Repeat("a", 4096)); !errors.Is(err, signin.ErrInvalidCode) {
		t.Fatalf("expected ErrInvalidCode for >4095 bytes")
	}
	if _, err := svc.SubmitCode(ctx, st.SignInID, strings.Repeat("ä", 2048)); !errors.Is(err, signin.ErrInvalidCode) {
		t.Fatalf("expected ErrInvalidCode for >4095 UTF-8 bytes")
	}
	if _, err := svc.SubmitCode(ctx, st.SignInID, "abc\x03def"); !errors.Is(err, signin.ErrInvalidCode) {
		t.Fatalf("expected ErrInvalidCode for control char")
	}

	// Submit first code, then a second code: state stays AWAITING_CODE and both reach the daemon.
	codeMarker1 := "CODE_MARKER_FIRST_111"
	codeMarker2 := "CODE_MARKER_SECOND_222"
	for _, c := range []string{"  " + codeMarker1 + " ", codeMarker2} {
		gotSt, err := svc.SubmitCode(ctx, st.SignInID, c)
		if err != nil || gotSt.State != apigen.SignInStateAwaitingCode {
			t.Fatalf("SubmitCode: %+v %v", gotSt, err)
		}
		_, data, err := conn.Read(ctx)
		if err != nil || !strings.Contains(string(data), strings.TrimSpace(c)) {
			t.Fatalf("daemon did not receive code: %s %v", data, err)
		}
	}

	// Send credential with marker secret and concurrently ping while PUT is gated in flight.
	credMarker := "CRED_SECRET_MARKER_888"
	credFrame := `{"type":"credential","harness":"claude","credential":{"accessToken":"` + credMarker + `","refreshToken":"ref-1"}}`
	if err := conn.Write(ctx, websocket.MessageText, []byte(credFrame)); err != nil {
		t.Fatalf("write credential: %v", err)
	}

	select {
	case <-eg.putStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for credential PUT to start")
	}

	// Start client read pump so coder/websocket can receive the server's Pong and final Close frame.
	closedErr := make(chan error, 1)
	go func() {
		_, _, err := conn.Read(ctx)
		closedErr <- err
	}()

	// Send a Ping while PUT is blocked in flight to verify the server's continuous read pump answers it!
	pingCtx, cancelPing := context.WithTimeout(ctx, 5*time.Second)
	defer cancelPing()
	if err := conn.Ping(pingCtx); err != nil {
		t.Fatalf("daemon ping was not answered during PUT to egress: %v", err)
	}

	// Release the gated PUT and expect StatusNormalClosure (1000) once PUT finishes.
	releasePut()
	select {
	case err := <-closedErr:
		if websocket.CloseStatus(err) != websocket.StatusNormalClosure {
			t.Fatalf("expected StatusNormalClosure, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for server close after PUT")
	}

	cur, err := svc.Get(st.SignInID)
	if err != nil || cur.State != apigen.SignInStateCompleted || cur.URL != nil {
		t.Fatalf("expected COMPLETED with cleared url, got %+v %v", cur, err)
	}
	nc.waitGivenUp(t, contID)

	eg.mu.Lock()
	if len(eg.putClaude) != 1 || !strings.Contains(eg.putClaude[0], credMarker) {
		t.Fatalf("egress did not receive credential: %v", eg.putClaude)
	}
	eg.mu.Unlock()

	// Zero-leak assertion: none of the markers appear in logs.
	logs := logBuf.String()
	for name, marker := range map[string]string{
		"token": token, "url": urlMarker, "code1": codeMarker1, "code2": codeMarker2, "cred": credMarker,
	} {
		if strings.Contains(logs, marker) {
			t.Errorf("log leaked %s marker", name)
		}
	}
}

func TestCancelDropsCredentialAndFailedAndRemovesContainer(t *testing.T) {
	svc, eg, nc, _, _ := newHarness(t)
	ctx := context.Background()

	st, err := svc.Start(ctx, "agy")
	if err != nil {
		t.Fatal(err)
	}
	nc.mu.Lock()
	token := nc.lastReq.Secrets["QITS_SIGN_IN_TOKEN"]
	wsURL := nc.lastReq.Environment["QITS_SIGN_IN_URL"]
	contID := nc.lastID
	nc.mu.Unlock()

	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + token}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()

	// Cancel from service side.
	cancelled, err := svc.Cancel(ctx, st.SignInID)
	if err != nil || cancelled.State != apigen.SignInStateCancelled {
		t.Fatalf("Cancel: %+v %v", cancelled, err)
	}

	// Even if a credential or failed frame crosses cancel, it is dropped and egress is untouched.
	_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"credential","harness":"agy","credential":{"accessToken":"a","refreshToken":"r"}}`))
	_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"failed","detail":"exit 1"}`))
	time.Sleep(50 * time.Millisecond)

	cur, _ := svc.Get(st.SignInID)
	if cur.State != apigen.SignInStateCancelled {
		t.Fatalf("state changed after cancel: %s", cur.State)
	}
	eg.mu.Lock()
	if len(eg.putAgy) != 0 {
		t.Fatalf("cancelled sign-in wrote to egress!")
	}
	eg.mu.Unlock()
	nc.waitGivenUp(t, contID)
}

func TestCleanupOrphans(t *testing.T) {
	svc, _, nc, _, _ := newHarness(t)
	ctx := context.Background()

	refExited := signin.ReferencePrefix + "old-1"
	refRunningFresh := signin.ReferencePrefix + "fresh-2"
	refRunningStale := signin.ReferencePrefix + "stale-3"
	refOther := "workspace:99"
	now := time.Now().UTC()
	nc.listed = []nodescontrol.Container{
		{ID: "c-exited", Consumer: signin.Consumer, Reference: &refExited, State: nodescontrol.StateExited, RequestedAt: now},
		{ID: "c-fresh", Consumer: signin.Consumer, Reference: &refRunningFresh, State: nodescontrol.StateRunning, RequestedAt: now},
		{ID: "c-stale", Consumer: signin.Consumer, Reference: &refRunningStale, State: nodescontrol.StateRunning, RequestedAt: now.Add(-30 * time.Minute)},
		{ID: "c-other", Consumer: signin.Consumer, Reference: &refOther, State: nodescontrol.StateExited, RequestedAt: now.Add(-30 * time.Minute)},
	}

	svc.CleanupOrphans(ctx)
	nc.mu.Lock()
	defer nc.mu.Unlock()
	if len(nc.givenUp) != 2 || nc.givenUp[0] != "c-exited" || nc.givenUp[1] != "c-stale" {
		t.Fatalf("unexpected givenUp: %v", nc.givenUp)
	}
}

func TestConcurrentSignInTokenDials(t *testing.T) {
	svc, _, nc, _, _ := newHarness(t)
	ctx := context.Background()

	if _, err := svc.Start(ctx, "claude"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	nc.mu.Lock()
	token := nc.lastReq.Secrets["QITS_SIGN_IN_TOKEN"]
	wsURL := nc.lastReq.Environment["QITS_SIGN_IN_URL"]
	contID := nc.lastID
	nc.mu.Unlock()

	const numDials = 8
	type dialResult struct {
		conn   *websocket.Conn
		status int
		err    error
	}
	results := make([]dialResult, numDials)
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(numDials)
	for i := range numDials {
		go func(idx int) {
			defer wg.Done()
			<-start
			conn, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
				HTTPHeader: http.Header{"Authorization": {"Bearer " + token}},
			})
			status := 0
			if resp != nil {
				status = resp.StatusCode
			}
			results[idx] = dialResult{conn: conn, status: status, err: err}
		}(i)
	}
	close(start)
	wg.Wait()

	var accepted, gone int
	for _, r := range results {
		if r.conn != nil {
			defer r.conn.CloseNow()
		}
		switch {
		case r.err == nil && r.status == http.StatusSwitchingProtocols:
			accepted++
		case r.err != nil && r.status == http.StatusGone:
			gone++
		default:
			t.Errorf("unexpected dial result: status=%d err=%v", r.status, r.err)
		}
	}
	if accepted != 1 || gone != numDials-1 {
		t.Fatalf("expected 1 accepted (101) and %d gone (410), got accepted=%d gone=%d", numDials-1, accepted, gone)
	}

	// Close the winning connection before server shutdown and confirm container cleanup.
	for _, r := range results {
		if r.conn != nil {
			r.conn.CloseNow()
		}
	}
	nc.waitGivenUp(t, contID)
}

func TestNonWebSocketRequestDoesNotConsumeToken(t *testing.T) {
	svc, _, nc, srv, _ := newHarness(t)
	ctx := context.Background()

	if _, err := svc.Start(ctx, "claude"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	nc.mu.Lock()
	token := nc.lastReq.Secrets["QITS_SIGN_IN_TOKEN"]
	wsURL := nc.lastReq.Environment["QITS_SIGN_IN_URL"]
	contID := nc.lastID
	nc.mu.Unlock()

	// Plain HTTP GET (no WebSocket upgrade headers) with a valid token must return 426
	// and MUST NOT consume the single-use token.
	httpURL := "http" + strings.TrimPrefix(wsURL, "ws")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, httpURL, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	httpResp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("plain HTTP GET failed: %v", err)
	}
	_ = httpResp.Body.Close()
	if httpResp.StatusCode != http.StatusUpgradeRequired {
		t.Fatalf("expected 426 Upgrade Required for non-WS request, got %d", httpResp.StatusCode)
	}

	// Valid WebSocket dial with the same token must still succeed (101).
	conn, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + token}},
	})
	if err != nil || resp == nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("expected 101 after non-WS request, got resp=%v err=%v", resp, err)
	}

	// Reusing the token after a successful WebSocket accept must return 410 Gone.
	_, resp, err = websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + token}},
	})
	if err == nil || resp == nil || resp.StatusCode != http.StatusGone {
		t.Fatalf("expected 410 for reused token, got resp=%v err=%v", resp, err)
	}

	conn.CloseNow()
	nc.waitGivenUp(t, contID)
}
