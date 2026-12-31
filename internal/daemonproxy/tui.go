package daemonproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

const (
	msgTooManyTUI     = "Too many active web terminal sessions; try again shortly."
	msgTUIUnavailable = "The web terminal is not available right now."
	msgTUIFailed      = "Could not start the web terminal."

	tuiReadLimit         = 1 << 20 // 1 MiB max client frame (supports large bracketed pastes)
	tuiReadBufSize       = 8 * 1024
	tuiWriteTimeout      = 15 * time.Second
	tuiDrainTimeout      = 2 * time.Second
	tuiTokenCheckTimeout = 10 * time.Second
	defaultTUIBinary     = "/usr/local/bin/qits"
)

// TUIOptions configures WS /workspaces/agent/{agentId}/tui (qits-6045), which
// runs `qits agents open --web <agentId>` in a per-viewer Linux PTY using only
// the viewer's verified JWT via QITS_TOKEN_FILE.
type TUIOptions struct {
	// Domain is QITS_DOMAIN, forwarded to the child CLI so it addresses
	// https://<app>.qits.<domain>. Falls back to os.Getenv("QITS_DOMAIN").
	Domain string
	// Binary is the qits CLI binary path. Empty resolves /usr/local/bin/qits,
	// falling back to `qits` on PATH.
	Binary string
	// MaxSessions caps concurrent web TUI sessions; <= 0 uses config.DefaultTUIMaxSessions.
	MaxSessions int
	// ShutdownGrace is the SIGTERM-to-SIGKILL grace period; <= 0 uses config.DefaultTUIShutdownGrace.
	ShutdownGrace time.Duration
	// ShutdownCtx is cancelled when the service shuts down so active TUI
	// sessions close cleanly and reap their child processes.
	ShutdownCtx context.Context
	// WaitGroup, when non-nil, tracks in-flight TUI sessions so shutdown can
	// wait until every child process is reaped and every temp dir removed.
	WaitGroup *sync.WaitGroup
	// TrustAnchors returns the active platform CA bundle PEM (or "").
	TrustAnchors func() string
	// TokenCheck validates a refreshed bearer credential from
	// {"type":"token","token":"..."} frames (auth.Normalizer.Check).
	TokenCheck func(ctx context.Context, authorization string) (string, *auth.Claims, error)
	// Command optionally overrides the binary and arguments spawned for an
	// agent (for tests). Nil runs `qits agents open --web <agentId>`.
	Command func(agentID string) (string, []string)
}

type tuiState struct {
	opts   TUIOptions
	mu     sync.Mutex
	active int
}

// ConfigureTUI sets the web TUI options on p.
func (p *Proxies) ConfigureTUI(opts TUIOptions) {
	p.tui.mu.Lock()
	defer p.tui.mu.Unlock()
	p.tui.opts = opts
}

// ActiveTUISessions returns the number of currently active web TUI sessions.
func (p *Proxies) ActiveTUISessions() int {
	p.tui.mu.Lock()
	defer p.tui.mu.Unlock()
	return p.tui.active
}

func (p *Proxies) tuiOpts() TUIOptions {
	p.tui.mu.Lock()
	defer p.tui.mu.Unlock()
	return p.tui.opts
}

func (p *Proxies) acquireTUISlot() bool {
	p.tui.mu.Lock()
	defer p.tui.mu.Unlock()
	limit := p.tui.opts.MaxSessions
	if limit <= 0 {
		limit = config.DefaultTUIMaxSessions
	}
	if p.tui.active >= limit {
		return false
	}
	p.tui.active++
	return true
}

func (p *Proxies) releaseTUISlot() {
	p.tui.mu.Lock()
	defer p.tui.mu.Unlock()
	if p.tui.active > 0 {
		p.tui.active--
	}
}

func (p *Proxies) serveTUI(w http.ResponseWriter, r *http.Request, agent store.AgentWorktree) {
	claims := auth.ClaimsFrom(r.Context())
	initialJWT := bearerToken(r, claims)
	if claims == nil || initialJWT == "" {
		respond(w, http.StatusUnauthorized, msgAuthRequired)
		return
	}

	opts := p.tuiOpts()
	shutdownCtx := opts.ShutdownCtx
	if shutdownCtx == nil {
		shutdownCtx = context.Background()
	}
	if shutdownCtx.Err() != nil {
		respond(w, http.StatusServiceUnavailable, msgTUIUnavailable)
		return
	}

	if !p.acquireTUISlot() {
		w.Header().Set("Retry-After", "5")
		respond(w, http.StatusServiceUnavailable, msgTooManyTUI)
		return
	}
	if opts.WaitGroup != nil {
		opts.WaitGroup.Add(1)
	}
	defer func() {
		p.releaseTUISlot()
		if opts.WaitGroup != nil {
			opts.WaitGroup.Done()
		}
	}()

	bin, args, err := resolveTUICommand(opts, agent.ID.String())
	if err != nil {
		p.log.Warn("web tui binary not available", "agent", agent.ID, "error", err)
		respond(w, http.StatusServiceUnavailable, msgTUIUnavailable)
		return
	}

	sessionDir, err := createTUISessionDir()
	if err != nil {
		p.log.Warn("web tui temp dir creation failed", "agent", agent.ID, "error", err)
		respond(w, http.StatusInternalServerError, msgTUIFailed)
		return
	}
	defer func() {
		if err := os.RemoveAll(sessionDir); err != nil {
			p.log.Warn("web tui temp dir cleanup failed", "dir", sessionDir, "error", err)
		}
	}()

	tokenPath := filepath.Join(sessionDir, "token")
	if err := writeTokenAtomic(sessionDir, tokenPath, initialJWT); err != nil {
		p.log.Warn("web tui token write failed", "agent", agent.ID, "error", err)
		respond(w, http.StatusInternalServerError, msgTUIFailed)
		return
	}

	caFile, err := writeTUICABundle(sessionDir, opts.TrustAnchors)
	if err != nil {
		p.log.Warn("web tui CA bundle write failed", "agent", agent.ID, "error", err)
		respond(w, http.StatusInternalServerError, msgTUIFailed)
		return
	}

	env := buildTUIEnv(opts, sessionDir, tokenPath, caFile)
	cols, rows := parseInitialSize(r)
	pty, err := openLinuxPTY(cols, rows)
	if err != nil {
		p.log.Warn("web tui PTY open failed", "agent", agent.ID, "error", err)
		respond(w, http.StatusInternalServerError, msgTUIFailed)
		return
	}
	slave, err := pty.openSlave()
	if err != nil {
		_ = pty.Close()
		p.log.Warn("web tui PTY slave open failed", "agent", agent.ID, "error", err)
		respond(w, http.StatusInternalServerError, msgTUIFailed)
		return
	}

	acceptOpts := &websocket.AcceptOptions{
		CompressionMode:    websocket.CompressionDisabled,
		InsecureSkipVerify: true,
	}
	if offersBearerProtocol(r.Header) {
		acceptOpts.Subprotocols = []string{auth.WebSocketBearerMarker}
	}
	ws, err := websocket.Accept(w, r, acceptOpts)
	if err != nil {
		_ = slave.Close()
		_ = pty.Close()
		return
	}
	ws.SetReadLimit(tuiReadLimit)

	cmd := exec.Command(bin, args...)
	cmd.Dir = sessionDir
	cmd.Env = env
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid:  true,
		Setctty: true,
		Ctty:    0,
	}
	if err := cmd.Start(); err != nil {
		_ = slave.Close()
		_ = pty.Close()
		p.log.Warn("web tui process start failed", "agent", agent.ID, "error", err)
		_ = ws.Close(websocket.StatusInternalError, "failed to start terminal")
		return
	}
	// Close the slave fd in the parent so master Read observes EIO/EOF when the child exits.
	_ = slave.Close()

	pid := cmd.Process.Pid
	grace := opts.ShutdownGrace
	if grace <= 0 {
		grace = config.DefaultTUIShutdownGrace
	}

	sessionCtx, sessionCancel := context.WithCancel(context.Background())
	defer sessionCancel()

	procDone := make(chan error, 1)
	go func() {
		procDone <- cmd.Wait()
	}()

	ptyDone := make(chan error, 1)
	go func() {
		ptyDone <- pumpPTYToWS(sessionCtx, pty, ws)
	}()

	wsReadDone := make(chan error, 1)
	go func() {
		wsReadDone <- p.pumpWSToPTY(sessionCtx, ws, pty, opts.TokenCheck, claims.Subject, sessionDir, tokenPath)
	}()

	var (
		procExited bool
		waitErr    error
		ptyClosed  bool
		wsReadEnd  bool
	)
	reap := func() {
		if procExited {
			return
		}
		_ = killProcessGroup(pid, syscall.SIGTERM)
		_ = pty.Close()
		timer := time.NewTimer(grace)
		select {
		case waitErr = <-procDone:
			procExited = true
			timer.Stop()
		case <-timer.C:
			_ = killProcessGroup(pid, syscall.SIGKILL)
			waitErr = <-procDone
			procExited = true
		}
	}
	finish := func(closeCode websocket.StatusCode, closeReason string, clean bool) {
		if clean && ptyClosed {
			_ = ws.Close(closeCode, closeReason)
			sessionCancel()
			_ = pty.Close()
		} else {
			sessionCancel()
			_ = pty.Close()
			_ = ws.CloseNow()
		}
		reap()
		if !ptyClosed {
			<-ptyDone
			ptyClosed = true
		}
		if !wsReadEnd {
			<-wsReadDone
			wsReadEnd = true
		}
	}

	select {
	case waitErr = <-procDone:
		procExited = true
		// Drain buffered PTY output so the browser receives final output before WS close.
		drain := time.NewTimer(tuiDrainTimeout)
		select {
		case <-ptyDone:
			ptyClosed = true
			drain.Stop()
		case <-drain.C:
		}
		if !ptyClosed {
			finish(0, "", false)
		} else if waitErr == nil {
			finish(websocket.StatusNormalClosure, "", true)
		} else {
			finish(websocket.StatusInternalError, "terminal process exited", true)
		}

	case ptyErr := <-ptyDone:
		ptyClosed = true
		if ptyErr == nil {
			// Normal EOF: wait briefly for child exit status so clean exit 0 still gets code 1000.
			timer := time.NewTimer(grace)
			select {
			case waitErr = <-procDone:
				procExited = true
				timer.Stop()
			case <-timer.C:
				reap()
			}
			if waitErr == nil {
				finish(websocket.StatusNormalClosure, "", true)
			} else {
				finish(websocket.StatusInternalError, "terminal process exited", true)
			}
		} else {
			finish(0, "", false)
		}

	case <-wsReadDone:
		wsReadEnd = true
		finish(0, "", false)

	case <-shutdownCtx.Done():
		_ = pty.Close()
		if !ptyClosed {
			drain := time.NewTimer(tuiDrainTimeout)
			select {
			case <-ptyDone:
				ptyClosed = true
				drain.Stop()
			case <-drain.C:
			}
		}
		finish(websocket.StatusGoingAway, "server shutting down", ptyClosed)
	}
}

// pumpPTYToWS streams PTY master output as UTF-8 text frames split on valid
// rune boundaries so a partial multibyte character never closes a browser WebSocket.
func pumpPTYToWS(ctx context.Context, pty *linuxPTY, ws *websocket.Conn) error {
	buf := make([]byte, tuiReadBufSize)
	cut := ""
	writeFrame := func(text string) error {
		if text == "" {
			return nil
		}
		wctx, cancel := context.WithTimeout(ctx, tuiWriteTimeout)
		err := ws.Write(wctx, websocket.MessageText, []byte(text))
		cancel()
		return err
	}
	for {
		n, err := pty.Read(buf)
		if n > 0 {
			var whole string
			whole, cut = wholeCharacters(cut + string(buf[:n]))
			if werr := writeFrame(whole); werr != nil {
				return werr
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				if cut != "" {
					if werr := writeFrame(strings.ToValidUTF8(cut, string(utf8.RuneError))); werr != nil {
						return werr
					}
				}
				return nil
			}
			return err
		}
	}
}

type tuiClientFrame struct {
	Type  string `json:"type"`
	Data  string `json:"data"`
	Cols  *int   `json:"cols"`
	Rows  *int   `json:"rows"`
	Token string `json:"token"`
}

func (p *Proxies) pumpWSToPTY(ctx context.Context, ws *websocket.Conn, pty *linuxPTY,
	check func(context.Context, string) (string, *auth.Claims, error),
	origSubject, sessionDir, tokenPath string) error {
	for {
		typ, payload, err := ws.Read(ctx)
		if err != nil {
			return err
		}
		switch typ {
		case websocket.MessageBinary:
			if len(payload) > 0 {
				if _, err := pty.Write(payload); err != nil {
					return err
				}
			}
		case websocket.MessageText:
			var frame tuiClientFrame
			if err := json.Unmarshal(payload, &frame); err != nil {
				continue
			}
			switch frame.Type {
			case "data":
				if frame.Data != "" {
					if _, err := pty.Write([]byte(frame.Data)); err != nil {
						return err
					}
				}
			case "resize":
				if frame.Cols != nil && frame.Rows != nil {
					pty.Resize(*frame.Cols, *frame.Rows)
				}
			case "token":
				p.refreshTUIToken(ctx, check, frame.Token, origSubject, sessionDir, tokenPath)
			}
		}
	}
}

func (p *Proxies) refreshTUIToken(ctx context.Context,
	check func(context.Context, string) (string, *auth.Claims, error),
	rawToken, origSubject, sessionDir, tokenPath string) {
	token := strings.TrimSpace(rawToken)
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		p.log.Warn("web tui token refresh rejected: malformed token")
		return
	}
	if strings.TrimSpace(origSubject) == "" {
		p.log.Warn("web tui token refresh rejected: session has no subject")
		return
	}
	if check == nil {
		p.log.Warn("web tui token refresh rejected: no token validator configured")
		return
	}
	verifyCtx, cancel := context.WithTimeout(ctx, tuiTokenCheckTimeout)
	defer cancel()
	jwt, claims, err := check(verifyCtx, "Bearer "+token)
	if err != nil || claims == nil || strings.TrimSpace(jwt) == "" {
		p.log.Warn("web tui token refresh rejected: invalid credential", "subject", origSubject, "error", err)
		return
	}
	if claims.Subject != origSubject {
		p.log.Warn("web tui token refresh rejected: subject mismatch",
			"expected", origSubject, "got", claims.Subject)
		return
	}
	if err := writeTokenAtomic(sessionDir, tokenPath, strings.TrimSpace(jwt)); err != nil {
		p.log.Warn("web tui token refresh write failed", "subject", origSubject, "error", err)
	}
}

// wholeCharacters splits data before an unfinished trailing UTF-8 character.
// Invalid bytes are replaced with the Unicode replacement character.
func wholeCharacters(data string) (whole, cut string) {
	for i := len(data) - 1; i >= 0 && i >= len(data)-utf8.UTFMax; i-- {
		if utf8.RuneStart(data[i]) {
			if !utf8.FullRuneInString(data[i:]) {
				data, cut = data[:i], data[i:]
			}
			break
		}
	}
	return strings.ToValidUTF8(data, string(utf8.RuneError)), cut
}

func bearerToken(r *http.Request, claims *auth.Claims) string {
	if claims != nil && strings.TrimSpace(claims.Raw) != "" {
		return strings.TrimSpace(claims.Raw)
	}
	h := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

func resolveTUICommand(opts TUIOptions, agentID string) (string, []string, error) {
	if opts.Command != nil {
		bin, args := opts.Command(agentID)
		if bin == "" {
			return "", nil, errors.New("empty TUI command")
		}
		return bin, args, nil
	}
	bin := strings.TrimSpace(opts.Binary)
	if bin != "" {
		path, err := exec.LookPath(bin)
		if err != nil {
			return "", nil, err
		}
		return path, []string{"agents", "open", "--web", agentID}, nil
	}
	if info, err := os.Stat(defaultTUIBinary); err == nil && !info.IsDir() {
		return defaultTUIBinary, []string{"agents", "open", "--web", agentID}, nil
	}
	path, err := exec.LookPath("qits")
	if err != nil {
		return "", nil, err
	}
	return path, []string{"agents", "open", "--web", agentID}, nil
}

func createTUISessionDir() (string, error) {
	dir, err := os.MkdirTemp("", "qits-web-tui-*")
	if err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	for _, sub := range []string{"config", "data", "cache", "tmp"} {
		if err := os.Mkdir(filepath.Join(dir, sub), 0o700); err != nil {
			_ = os.RemoveAll(dir)
			return "", err
		}
	}
	return dir, nil
}

func writeTokenAtomic(dir, path, token string) error {
	f, err := os.CreateTemp(dir, ".token-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		return err
	}
	if _, err := io.WriteString(f, token); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	ok = true
	return nil
}

var systemCABundles = []string{
	"/etc/pki/tls/certs/ca-bundle.crt",
	"/etc/ssl/certs/ca-certificates.crt",
	"/etc/ssl/ca-bundle.pem",
	"/etc/ssl/cert.pem",
}

func writeTUICABundle(sessionDir string, anchorsFn func() string) (string, error) {
	if anchorsFn == nil {
		return "", nil
	}
	anchors := strings.TrimSpace(anchorsFn())
	if anchors == "" {
		return "", nil
	}
	var buf bytes.Buffer
	var base []byte
	if envFile := strings.TrimSpace(os.Getenv("SSL_CERT_FILE")); envFile != "" {
		base, _ = os.ReadFile(envFile)
	}
	if len(base) == 0 {
		for _, p := range systemCABundles {
			if raw, err := os.ReadFile(p); err == nil && len(raw) > 0 {
				base = raw
				break
			}
		}
	}
	if len(base) > 0 {
		buf.Write(base)
		if base[len(base)-1] != '\n' {
			buf.WriteByte('\n')
		}
	}
	buf.WriteString(anchors)
	buf.WriteByte('\n')
	bundlePath := filepath.Join(sessionDir, "ca-bundle.pem")
	if err := os.WriteFile(bundlePath, buf.Bytes(), 0o600); err != nil {
		return "", err
	}
	return bundlePath, nil
}

func buildTUIEnv(opts TUIOptions, sessionDir, tokenPath, caFile string) []string {
	pathVal := strings.TrimSpace(os.Getenv("PATH"))
	if pathVal == "" {
		pathVal = "/usr/local/bin:/usr/bin:/bin"
	}
	env := []string{
		"PATH=" + pathVal,
		"HOME=" + sessionDir,
		"XDG_CONFIG_HOME=" + filepath.Join(sessionDir, "config"),
		"XDG_DATA_HOME=" + filepath.Join(sessionDir, "data"),
		"XDG_CACHE_HOME=" + filepath.Join(sessionDir, "cache"),
		"TMPDIR=" + filepath.Join(sessionDir, "tmp"),
		"TERM=xterm-256color",
		"COLORTERM=truecolor",
		"LANG=C.UTF-8",
		"QITS_TOKEN_FILE=" + tokenPath,
		"QITS_AUTO_UPDATE=off",
	}
	domain := strings.TrimSpace(opts.Domain)
	if domain == "" {
		domain = strings.TrimSpace(os.Getenv("QITS_DOMAIN"))
	}
	if domain != "" {
		env = append(env, "QITS_DOMAIN="+domain)
	}
	if caFile != "" {
		env = append(env, "SSL_CERT_FILE="+caFile)
	} else {
		if v := strings.TrimSpace(os.Getenv("SSL_CERT_FILE")); v != "" {
			env = append(env, "SSL_CERT_FILE="+v)
		}
		if v := strings.TrimSpace(os.Getenv("SSL_CERT_DIR")); v != "" {
			env = append(env, "SSL_CERT_DIR="+v)
		}
	}
	// Forward configured QITS_*_URL / QITS_URL_* service overrides, excluding
	// resource/DB URLs and any URL carrying credentials.
	for _, entry := range os.Environ() {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || !isServiceURLOverride(name, value) {
			continue
		}
		env = append(env, name+"="+strings.TrimSpace(value))
	}
	return env
}

func isServiceURLOverride(name, value string) bool {
	if !strings.HasPrefix(name, "QITS_") {
		return false
	}
	if !strings.HasSuffix(name, "_URL") && !strings.HasPrefix(name, "QITS_URL_") {
		return false
	}
	if strings.HasPrefix(name, "QITS_RESOURCE_") ||
		name == "QITS_TRUST_ANCHORS_URL" ||
		name == "QITS_WORKLOAD_CERTIFICATE_URL" ||
		(strings.HasPrefix(name, "QITS_WORKSPACES_") && name != "QITS_WORKSPACES_URL") {
		return false
	}
	u, err := url.Parse(strings.TrimSpace(value))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return false
	}
	return true
}

func parseInitialSize(r *http.Request) (int, int) {
	cols, rows := defaultTUICols, defaultTUIRows
	q := r.URL.Query()
	if c, err := strconv.Atoi(q.Get("cols")); err == nil && c > 0 {
		cols = min(c, maxTUICols)
	}
	if rw, err := strconv.Atoi(q.Get("rows")); err == nil && rw > 0 {
		rows = min(rw, maxTUIRows)
	}
	return cols, rows
}
