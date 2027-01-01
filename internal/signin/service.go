// Package signin orchestrates short-lived sign-in containers for Claude and
// Antigravity, relays authorization URLs and codes over a single-use bearer
// WebSocket (qits-workspace-godaemon/docs/sign-in-socket.md), hands credentials
// write-only to qits-egress, and monitors shared login issues (qits-5829).
package signin

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/egress"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

const (
	// Consumer is the nodes-control consumer name for sign-in containers.
	Consumer = "qits-workspaces"
	// ReferencePrefix identifies sign-in containers in nodes-control for orphan cleanup.
	ReferencePrefix = "sign-in:"
	// SocketPath is the direct-ingress WebSocket route for sign-in containers.
	SocketPath = "/workspaces/sign-in/{signInId}"
	// DefaultMemoryMb is the default memory limit for sign-in containers (1024 MiB).
	DefaultMemoryMb = 1024
	// DefaultConnectTimeout covers a cold image pull (up to 9 min) plus startup.
	DefaultConnectTimeout = 10 * time.Minute
	// DefaultExpiryWarning is the warning threshold before refreshExpiresAt.
	DefaultExpiryWarning = 72 * time.Hour

	maxFrameBytes = 64 * 1024
	maxCodeBytes  = 4095
	putTimeout    = 30 * time.Second
	cleanupGrace  = 20 * time.Minute
)

var (
	ErrInvalidHarness = errors.New("harness must be claude or agy")
	ErrSignInRunning  = errors.New("a sign-in is already running for this harness")
	ErrNotFound       = errors.New("sign-in not found")
	ErrNotAwaiting    = errors.New("sign-in is not awaiting a code")
	ErrInvalidCode    = errors.New("authorization code must be 1 to 4095 UTF-8 bytes on a single line without control characters")
	ErrNoNode         = errors.New("no healthy Docker node is available for sign-in")
)

// EgressClient is the write-only credential hand-over and non-secret metadata client.
type EgressClient interface {
	ClaudeCredential(ctx context.Context) (egress.ClaudeStatus, error)
	AgyCredential(ctx context.Context) (egress.AgyStatus, error)
	PutClaudeCredential(ctx context.Context, body json.RawMessage) error
	PutAgyCredential(ctx context.Context, body json.RawMessage) error
}

// ContainerClient is the subset of nodescontrol.Client needed to launch and clean up sign-in containers.
type ContainerClient interface {
	ListNodes(ctx context.Context) ([]nodescontrol.Node, error)
	ListResources(ctx context.Context) ([]nodescontrol.Resources, error)
	ListContainers(ctx context.Context, consumer string) ([]nodescontrol.Container, error)
	PutContainer(ctx context.Context, id string, req nodescontrol.Request) (nodescontrol.Container, bool, error)
	GetContainer(ctx context.Context, id string) (nodescontrol.Container, bool, error)
	GiveUpContainer(ctx context.Context, id string) (bool, error)
}

// PlacementLister reads configured placement nodes.
type PlacementLister interface {
	ListPlacementNodes(ctx context.Context) ([]store.PlacementNode, error)
}

// Service manages interactive harness sign-ins and live login status.
type Service struct {
	Egress        EgressClient
	Containers    ContainerClient
	Placement     PlacementLister
	TrustAnchors  func() string
	RegistryLogin func(ctx context.Context) (*nodescontrol.RegistryLogin, error)
	Domain        string
	DaemonHost    string
	Image         string
	MemoryMb      int
	ExpiryWarning time.Duration
	// ConnectTimeout bounds how long a sign-in token stays valid before the daemon connects.
	ConnectTimeout time.Duration
	// SignInURLBase overrides wss://<daemonHost>.qits.<domain>/workspaces/sign-in/ in tests.
	SignInURLBase string
	// OnLoginStored is invoked asynchronously after a new credential is stored in qits-egress.
	OnLoginStored func(ctx context.Context)
	Clock         func() time.Time
	Log           *slog.Logger

	mu              sync.Mutex
	attempts        map[string]*attempt
	activeByHarness map[string]string
	activeByContID  map[string]string
}

type attempt struct {
	id          string
	containerID string
	harness     string

	// acceptMu serializes WebSocket upgrade attempts for this sign-in so
	// concurrent or back-to-back dials cannot race between websocket.Accept
	// and token consumption. Lock order: acceptMu -> Service.mu (only
	// ServeSocket acquires acceptMu).
	acceptMu  sync.Mutex
	token     []byte // single-use bearer; wiped on WS accept or teardown
	tokenUsed bool

	state     apigen.SignInState
	url       *string // cleared on terminal state; never logged
	detail    *string
	startedAt time.Time
	updatedAt time.Time

	cancelled bool
	storing   bool // true while PUT to qits-egress is in flight
	conn      *websocket.Conn
	writeMu   sync.Mutex

	connectTimer *time.Timer
	cleanupOnce  sync.Once
}

func (a *attempt) terminal() bool {
	return a.state == apigen.SignInStateCompleted ||
		a.state == apigen.SignInStateFailed ||
		a.state == apigen.SignInStateCancelled
}

func (a *attempt) snapshot() apigen.SignInStatus {
	var urlCopy, detailCopy *string
	if a.url != nil {
		v := *a.url
		urlCopy = &v
	}
	if a.detail != nil {
		v := *a.detail
		detailCopy = &v
	}
	h, _ := apigen.ParseSignInHarness(a.harness)
	return apigen.SignInStatus{
		SignInID:  a.id,
		Harness:   h,
		State:     a.state,
		URL:       urlCopy,
		Detail:    detailCopy,
		StartedAt: a.startedAt.UTC(),
		UpdatedAt: a.updatedAt.UTC(),
	}
}

func (s *Service) init() {
	if s.attempts == nil {
		s.attempts = map[string]*attempt{}
		s.activeByHarness = map[string]string{}
		s.activeByContID = map[string]string{}
	}
}

func (s *Service) now() time.Time {
	if s.Clock != nil {
		return s.Clock()
	}
	return time.Now().UTC()
}

func (s *Service) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

func (s *Service) memoryMb() int {
	if s.MemoryMb > 0 {
		return s.MemoryMb
	}
	return DefaultMemoryMb
}

func (s *Service) connectTimeout() time.Duration {
	if s.ConnectTimeout > 0 {
		return s.ConnectTimeout
	}
	return DefaultConnectTimeout
}

func (s *Service) expiryWarning() time.Duration {
	if s.ExpiryWarning > 0 {
		return s.ExpiryWarning
	}
	return DefaultExpiryWarning
}

func (s *Service) daemonHost() string {
	if strings.TrimSpace(s.DaemonHost) != "" {
		return strings.TrimSpace(s.DaemonHost)
	}
	return "workspaces"
}

func (s *Service) signInURL(id string) string {
	if s.SignInURLBase != "" {
		return strings.TrimRight(s.SignInURLBase, "/") + "/" + id
	}
	return "wss://" + s.daemonHost() + ".qits." + s.Domain + "/workspaces/sign-in/" + id
}

// KeepContainer reports whether containerID belongs to a currently active sign-in,
// so ReconcileContainers does not reap it prematurely.
func (s *Service) KeepContainer(containerID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activeByContID == nil {
		return false
	}
	id, ok := s.activeByContID[containerID]
	if !ok {
		return false
	}
	a := s.attempts[id]
	return a != nil && !a.terminal()
}

// ListLogins live-queries qits-egress metadata for Claude and Antigravity.
func (s *Service) ListLogins(ctx context.Context) apigen.HarnessLoginsResponse {
	now := s.now()
	s.mu.Lock()
	s.init()
	activeClaude := s.activeIDLocked("claude")
	activeAgy := s.activeIDLocked("agy")
	s.mu.Unlock()

	claude := s.claudeLoginStatus(ctx, now, activeClaude)
	agy := s.agyLoginStatus(ctx, now, activeAgy)
	return apigen.HarnessLoginsResponse{Logins: []apigen.HarnessLoginStatus{claude, agy}}
}

func (s *Service) activeIDLocked(harness string) *string {
	id, ok := s.activeByHarness[harness]
	if !ok || id == "" {
		return nil
	}
	if a := s.attempts[id]; a == nil || a.terminal() {
		return nil
	}
	return &id
}

func (s *Service) claudeLoginStatus(ctx context.Context, now time.Time, activeID *string) apigen.HarnessLoginStatus {
	out := apigen.HarnessLoginStatus{
		Harness:          apigen.SignInHarnessClaude,
		Held:             false,
		Usable:           false,
		State:            apigen.HarnessLoginStateUnavailable,
		ExpiresAt:        nil,
		RefreshExpiresAt: nil,
		IDTokenEmail:     nil,
		Source:           nil,
		UpdatedAt:        nil,
		LastRefreshAt:    nil,
		LastRefreshError: nil,
		ActiveSignInID:   activeID,
	}
	if s.Egress == nil {
		return out
	}
	st, err := s.Egress.ClaudeCredential(ctx)
	if err != nil {
		return out
	}
	out.Held = st.Held
	out.Usable = st.Usable
	out.ExpiresAt = st.ExpiresAt
	out.RefreshExpiresAt = st.RefreshExpiresAt
	out.Source = st.Source
	out.UpdatedAt = st.UpdatedAt
	out.LastRefreshAt = st.LastRefreshAt
	out.LastRefreshError = st.LastRefreshError
	out.State = classifyLoginState(st.Held, st.Usable, st.LastRefreshError, st.RefreshExpiresAt, now, s.expiryWarning())
	return out
}

func (s *Service) agyLoginStatus(ctx context.Context, now time.Time, activeID *string) apigen.HarnessLoginStatus {
	out := apigen.HarnessLoginStatus{
		Harness:          apigen.SignInHarnessAgy,
		Held:             false,
		Usable:           false,
		State:            apigen.HarnessLoginStateUnavailable,
		ExpiresAt:        nil,
		RefreshExpiresAt: nil,
		IDTokenEmail:     nil,
		Source:           nil,
		UpdatedAt:        nil,
		LastRefreshAt:    nil,
		LastRefreshError: nil,
		ActiveSignInID:   activeID,
	}
	if s.Egress == nil {
		return out
	}
	st, err := s.Egress.AgyCredential(ctx)
	if err != nil {
		return out
	}
	out.Held = st.Held
	out.Usable = st.Usable
	out.ExpiresAt = st.ExpiresAt
	out.IDTokenEmail = st.IDTokenEmail
	out.Source = st.Source
	out.UpdatedAt = st.UpdatedAt
	out.LastRefreshAt = st.LastRefreshAt
	out.LastRefreshError = st.LastRefreshError
	out.State = classifyLoginState(st.Held, st.Usable, st.LastRefreshError, nil, now, 0)
	return out
}

func classifyLoginState(held, usable bool, lastRefreshErr *string, refreshExpiresAt *time.Time, now time.Time, warning time.Duration) apigen.HarnessLoginState {
	if !held {
		return apigen.HarnessLoginStateMissing
	}
	if !usable || (lastRefreshErr != nil && strings.TrimSpace(*lastRefreshErr) != "") {
		return apigen.HarnessLoginStateFailed
	}
	if warning > 0 && refreshExpiresAt != nil && refreshExpiresAt.Sub(now) <= warning {
		return apigen.HarnessLoginStateExpiring
	}
	return apigen.HarnessLoginStateOk
}

// Start creates a new sign-in attempt and launches its short-lived container.
func (s *Service) Start(ctx context.Context, harness string) (apigen.SignInStatus, error) {
	if harness != "claude" && harness != "agy" {
		return apigen.SignInStatus{}, ErrInvalidHarness
	}
	if s.Containers == nil {
		return apigen.SignInStatus{}, ErrNoNode
	}

	nodeName, err := s.pickNode(ctx)
	if err != nil {
		return apigen.SignInStatus{}, err
	}

	tokBytes := make([]byte, 32)
	if _, err := rand.Read(tokBytes); err != nil {
		return apigen.SignInStatus{}, fmt.Errorf("could not generate sign-in token")
	}
	token := []byte(base64.RawURLEncoding.EncodeToString(tokBytes))
	signInID := uuid.NewString()
	containerID := uuid.NewString()
	now := s.now()

	a := &attempt{
		id:          signInID,
		containerID: containerID,
		harness:     harness,
		token:       token,
		state:       apigen.SignInStateStarting,
		startedAt:   now,
		updatedAt:   now,
	}

	s.mu.Lock()
	s.init()
	if curID, ok := s.activeByHarness[harness]; ok {
		if cur := s.attempts[curID]; cur != nil && !cur.terminal() {
			s.mu.Unlock()
			return apigen.SignInStatus{}, ErrSignInRunning
		}
	}
	s.attempts[signInID] = a
	s.activeByHarness[harness] = signInID
	s.activeByContID[containerID] = signInID
	s.mu.Unlock()

	secrets := map[string]string{
		"QITS_SIGN_IN_TOKEN": string(token),
	}
	if s.TrustAnchors != nil {
		if anchors := strings.TrimSpace(s.TrustAnchors()); anchors != "" {
			secrets["QITS_TRUST_ANCHORS"] = anchors
		}
	}
	req := nodescontrol.Request{
		Consumer:  Consumer,
		Reference: ReferencePrefix + signInID,
		MemoryMb:  s.memoryMb(),
		Node:      nodeName,
		Image:     s.Image,
		User:      "1000",
		Init:      true,
		Job:       true,
		Restart:   &nodescontrol.Restart{Policy: "no"},
		Environment: map[string]string{
			"QITS_AGENT_DAEMON_MODE": "sign-in",
			"QITS_SIGN_IN_HARNESS":   harness,
			"QITS_SIGN_IN_URL":       s.signInURL(signInID),
			"QITS_DOMAIN":            s.Domain,
			"QITS_EGRESS":            "off",
		},
		Secrets: secrets,
	}
	if s.RegistryLogin != nil {
		if login, err := s.RegistryLogin(ctx); err == nil && login != nil {
			req.RegistryLogin = login
		}
	}

	if _, _, err := s.Containers.PutContainer(ctx, containerID, req); err != nil {
		s.mu.Lock()
		wipeBytes(a.token)
		a.token = nil
		delete(s.attempts, signInID)
		if s.activeByHarness[harness] == signInID {
			delete(s.activeByHarness, harness)
		}
		delete(s.activeByContID, containerID)
		s.mu.Unlock()
		s.giveUpContainer(a)
		s.log().Warn("sign-in container launch failed", "signInId", signInID, "harness", harness, "node", nodeName)
		return apigen.SignInStatus{}, ErrNoNode
	}

	s.mu.Lock()
	if !a.terminal() && !a.tokenUsed {
		a.connectTimer = time.AfterFunc(s.connectTimeout(), func() {
			s.onConnectTimeout(a)
		})
	}
	snap := a.snapshot()
	s.mu.Unlock()

	s.log().Info("started harness sign-in", "signInId", signInID, "harness", harness, "node", nodeName)
	return snap, nil
}

// Get returns the current status of a sign-in attempt.
func (s *Service) Get(signInID string) (apigen.SignInStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.attempts[signInID]
	if a == nil {
		return apigen.SignInStatus{}, ErrNotFound
	}
	return a.snapshot(), nil
}

// ValidateCode trims surrounding whitespace and enforces 1..4095 UTF-8 bytes,
// single line, and no control characters. Never quotes raw in errors.
func ValidateCode(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) == 0 || len(trimmed) > maxCodeBytes {
		return "", ErrInvalidCode
	}
	if strings.ContainsFunc(trimmed, unicode.IsControl) {
		return "", ErrInvalidCode
	}
	return trimmed, nil
}

// SubmitCode validates and forwards an authorization code to the daemon.
// State remains AWAITING_CODE so further codes can be submitted until credential or failed.
func (s *Service) SubmitCode(ctx context.Context, signInID, rawCode string) (apigen.SignInStatus, error) {
	code, err := ValidateCode(rawCode)
	if err != nil {
		return apigen.SignInStatus{}, err
	}
	s.mu.Lock()
	a := s.attempts[signInID]
	if a == nil {
		s.mu.Unlock()
		return apigen.SignInStatus{}, ErrNotFound
	}
	if a.state != apigen.SignInStateAwaitingCode || a.cancelled || a.conn == nil {
		s.mu.Unlock()
		return apigen.SignInStatus{}, ErrNotAwaiting
	}
	conn := a.conn
	snap := a.snapshot()
	s.mu.Unlock()

	frame, err := json.Marshal(struct {
		Type string `json:"type"`
		Code string `json:"code"`
	}{Type: "code", Code: code})
	if err != nil {
		return apigen.SignInStatus{}, ErrInvalidCode
	}
	if err := a.writeFrame(ctx, conn, frame); err != nil {
		return apigen.SignInStatus{}, fmt.Errorf("could not forward authorization code")
	}
	return snap, nil
}

// Cancel cancels an active sign-in, drops any subsequent credential/failed frames,
// sends cancel to the daemon if connected, and always removes the container.
func (s *Service) Cancel(ctx context.Context, signInID string) (apigen.SignInStatus, error) {
	s.mu.Lock()
	a := s.attempts[signInID]
	if a == nil {
		s.mu.Unlock()
		return apigen.SignInStatus{}, ErrNotFound
	}
	conn := a.conn
	if !a.terminal() {
		a.cancelled = true
		a.state = apigen.SignInStateCancelled
		a.url = nil
		a.detail = nil
		a.updatedAt = s.now()
		wipeBytes(a.token)
		a.token = nil
		if a.connectTimer != nil {
			a.connectTimer.Stop()
		}
		if s.activeByHarness[a.harness] == a.id {
			delete(s.activeByHarness, a.harness)
		}
		delete(s.activeByContID, a.containerID)
	}
	snap := a.snapshot()
	s.mu.Unlock()

	if conn != nil {
		_ = a.writeFrame(ctx, conn, []byte(`{"type":"cancel"}`))
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}
	s.giveUpContainer(a)
	return snap, nil
}

// Close cancels every active sign-in and gives up their containers on service shutdown.
func (s *Service) Close(ctx context.Context) {
	s.mu.Lock()
	var ids []string
	for id, a := range s.attempts {
		if !a.terminal() {
			ids = append(ids, id)
		}
	}
	s.mu.Unlock()
	for _, id := range ids {
		_, _ = s.Cancel(ctx, id)
	}
}

// CleanupOrphans gives up any sign-in containers in nodes-control that are not
// actively tracked by this process and are either already ended or past the orphan grace.
func (s *Service) CleanupOrphans(ctx context.Context) {
	if s.Containers == nil {
		return
	}
	listed, err := s.Containers.ListContainers(ctx, Consumer)
	if err != nil {
		return
	}
	cutoff := s.now().Add(-cleanupGrace)
	for _, c := range listed {
		if c.Reference == nil || !strings.HasPrefix(*c.Reference, ReferencePrefix) {
			continue
		}
		if c.Wanted == "ended" || s.KeepContainer(c.ID) {
			continue
		}
		terminal := c.State == nodescontrol.StateExited || c.State == nodescontrol.StateFailed ||
			c.State == nodescontrol.StateStopped || c.State == nodescontrol.StateGone
		stale := !c.RequestedAt.IsZero() && c.RequestedAt.Before(cutoff)
		if !terminal && !stale {
			continue
		}
		if _, err := s.Containers.GiveUpContainer(ctx, c.ID); err != nil {
			s.log().Warn("could not give up orphaned sign-in container", "container", c.ID, "error", err)
		} else {
			s.log().Info("gave up orphaned sign-in container", "container", c.ID, "state", c.State)
		}
	}
}

func (s *Service) onConnectTimeout(a *attempt) {
	s.mu.Lock()
	if a.terminal() || a.tokenUsed {
		s.mu.Unlock()
		return
	}
	msg := "sign-in container did not connect in time"
	a.state = apigen.SignInStateFailed
	a.url = nil
	a.detail = &msg
	a.updatedAt = s.now()
	wipeBytes(a.token)
	a.token = nil
	if s.activeByHarness[a.harness] == a.id {
		delete(s.activeByHarness, a.harness)
	}
	delete(s.activeByContID, a.containerID)
	s.mu.Unlock()

	s.giveUpContainer(a)
}

func (s *Service) giveUpContainer(a *attempt) {
	if s.Containers == nil || a.containerID == "" {
		return
	}
	a.cleanupOnce.Do(func() {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if _, err := s.Containers.GiveUpContainer(ctx, a.containerID); err != nil {
				s.log().Warn("could not give up sign-in container", "signInId", a.id, "container", a.containerID, "error", err)
			}
		}()
	})
}

func (s *Service) pickNode(ctx context.Context) (string, error) {
	nodes, err := s.Containers.ListNodes(ctx)
	if err != nil {
		return "", ErrNoNode
	}
	resources, err := s.Containers.ListResources(ctx)
	if err != nil {
		return "", ErrNoNode
	}
	resByID := map[string]nodescontrol.Resources{}
	for _, r := range resources {
		resByID[r.NodeID] = r
	}

	var allowed []string
	if s.Placement != nil {
		if listed, err := s.Placement.ListPlacementNodes(ctx); err == nil && len(listed) > 0 {
			for _, p := range listed {
				if p.Name == "*" {
					allowed = nil
					break
				}
				allowed = append(allowed, p.Name)
			}
		}
	}

	needBytes := int64(s.memoryMb()) * 1024 * 1024
	bestName := ""
	bestFree := int64(-1)
	for _, n := range nodes {
		if !n.Capabilities.Docker || n.LastContactAt == nil {
			continue
		}
		if n.Maintenance != nil && n.Maintenance.Containers == "stop" {
			continue
		}
		if len(allowed) > 0 && !slices.Contains(allowed, n.Target) {
			continue
		}
		r, ok := resByID[n.ID]
		if ok && (r.State == "down" || r.State == "offline") {
			continue
		}
		var free int64
		if ok && r.ContainerMemory != nil {
			free = r.ContainerMemory.FreeBytes
		} else if ok && r.Memory != nil {
			free = r.Memory.AvailableBytes
		} else {
			free = needBytes
		}
		if free < needBytes {
			continue
		}
		if bestName == "" || free > bestFree {
			bestName = n.Target
			bestFree = free
		}
	}
	if bestName == "" {
		return "", ErrNoNode
	}
	return bestName, nil
}

func (a *attempt) writeFrame(ctx context.Context, conn *websocket.Conn, data []byte) error {
	a.writeMu.Lock()
	defer a.writeMu.Unlock()
	wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return conn.Write(wctx, websocket.MessageText, data)
}

func wipeBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
