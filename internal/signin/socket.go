package signin

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
)

type inboundFrame struct {
	Type       string          `json:"type"`
	State      string          `json:"state"`
	Detail     string          `json:"detail"`
	URL        string          `json:"url"`
	Harness    string          `json:"harness"`
	Credential json.RawMessage `json:"credential"`
}

// ServeSocket handles GET /workspaces/sign-in/{signInId} for the short-lived sign-in daemon.
// It validates the single-use bearer token in constant time, consumes the token only once
// the WebSocket upgrade is accepted, and returns 4xx (never 502/503/504) for unknown, ended,
// or already-used sign-ins.
func (s *Service) ServeSocket(w http.ResponseWriter, r *http.Request) {
	signInID := r.PathValue("signInId")
	if signInID == "" {
		signInID = strings.TrimPrefix(r.URL.Path, "/workspaces/sign-in/")
	}
	if signInID == "" || strings.Contains(signInID, "/") {
		http.Error(w, "invalid sign-in id", http.StatusBadRequest)
		return
	}

	scheme, presented, ok := strings.Cut(strings.TrimSpace(r.Header.Get("Authorization")), " ")
	presented = strings.TrimSpace(presented)
	if !ok || !strings.EqualFold(scheme, "bearer") || presented == "" {
		http.Error(w, "missing bearer token", http.StatusUnauthorized)
		return
	}

	s.mu.Lock()
	a := s.attempts[signInID]
	s.mu.Unlock()
	if a == nil {
		http.Error(w, "unknown sign-in", http.StatusNotFound)
		return
	}

	// Serialize WebSocket upgrade and token consumption per attempt (lock order:
	// a.acceptMu -> s.mu) so concurrent or back-to-back dials cannot both pass
	// validation before the first marks tokenUsed, while keeping websocket.Accept
	// outside s.mu and preserving the invariant that a failed/non-WS upgrade does
	// not consume the token.
	a.acceptMu.Lock()

	s.mu.Lock()
	if a.terminal() || a.tokenUsed || len(a.token) == 0 {
		s.mu.Unlock()
		a.acceptMu.Unlock()
		http.Error(w, "sign-in ended or token already used", http.StatusGone)
		return
	}
	if subtle.ConstantTimeCompare([]byte(presented), a.token) != 1 {
		s.mu.Unlock()
		a.acceptMu.Unlock()
		http.Error(w, "invalid bearer token", http.StatusUnauthorized)
		return
	}
	s.mu.Unlock()

	// Accept the WebSocket BEFORE consuming the single-use token.
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		a.acceptMu.Unlock()
		return
	}

	s.mu.Lock()
	if a.terminal() || a.tokenUsed || len(a.token) == 0 {
		cancelled := a.cancelled
		s.mu.Unlock()
		a.acceptMu.Unlock()
		if cancelled {
			_ = conn.Close(websocket.StatusNormalClosure, "")
		} else {
			_ = conn.Close(websocket.StatusPolicyViolation, "")
		}
		return
	}
	a.tokenUsed = true
	wipeBytes(a.token)
	a.token = nil
	a.conn = conn
	if a.connectTimer != nil {
		a.connectTimer.Stop()
	}
	s.mu.Unlock()
	a.acceptMu.Unlock()

	conn.SetReadLimit(maxFrameBytes)
	s.pumpSocket(r.Context(), a, conn)
}

// pumpSocket keeps reading continuously (including during PUT to qits-egress) so
// coder/websocket answers the daemon's 20 s pings within its 5 s pong timeout.
func (s *Service) pumpSocket(ctx context.Context, a *attempt, conn *websocket.Conn) {
	defer s.giveUpContainer(a)
	defer func() {
		s.mu.Lock()
		if a.conn == conn {
			a.conn = nil
		}
		if !a.terminal() && !a.storing {
			if a.cancelled {
				a.state = apigen.SignInStateCancelled
				a.url = nil
			} else {
				msg := "sign-in connection lost"
				a.state = apigen.SignInStateFailed
				a.url = nil
				a.detail = &msg
			}
			a.updatedAt = s.now()
			if s.activeByHarness[a.harness] == a.id {
				delete(s.activeByHarness, a.harness)
			}
			delete(s.activeByContID, a.containerID)
		}
		s.mu.Unlock()
	}()

	for {
		kind, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		if kind != websocket.MessageText {
			continue
		}
		var f inboundFrame
		if json.Unmarshal(data, &f) != nil {
			continue
		}
		switch f.Type {
		case "progress":
			s.handleProgress(a, f)
		case "credential":
			// Hand off to a goroutine so this read loop stays active to answer daemon pings during PUT.
			go s.handleCredential(a, conn, f.Harness, f.Credential)
		case "failed":
			s.handleFailed(a, conn, f.Detail)
			return
		}
	}
}

func (s *Service) handleProgress(a *attempt, f inboundFrame) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a.cancelled || a.terminal() {
		return
	}
	switch f.State {
	case "STARTING":
		if a.state == apigen.SignInStateStarting && strings.TrimSpace(f.Detail) != "" {
			d := strings.TrimSpace(f.Detail)
			a.detail = &d
			a.updatedAt = s.now()
		}
	case "AWAITING_CODE":
		if strings.TrimSpace(f.URL) != "" {
			u := strings.TrimSpace(f.URL)
			a.state = apigen.SignInStateAwaitingCode
			a.url = &u
			a.detail = nil
			a.updatedAt = s.now()
		}
	}
}

func (s *Service) handleFailed(a *attempt, conn *websocket.Conn, detail string) {
	s.mu.Lock()
	if a.cancelled || a.terminal() {
		// Drop failed frames arriving after our own cancel.
		s.mu.Unlock()
		return
	}
	msg := strings.TrimSpace(detail)
	if msg == "" {
		msg = "the " + a.harness + " sign-in failed"
	}
	a.state = apigen.SignInStateFailed
	a.url = nil
	a.detail = &msg
	a.updatedAt = s.now()
	if s.activeByHarness[a.harness] == a.id {
		delete(s.activeByHarness, a.harness)
	}
	delete(s.activeByContID, a.containerID)
	s.mu.Unlock()

	_ = conn.Close(websocket.StatusNormalClosure, "")
	s.giveUpContainer(a)
}

func (s *Service) handleCredential(a *attempt, conn *websocket.Conn, harness string, body json.RawMessage) {
	s.mu.Lock()
	if a.cancelled || a.terminal() || a.storing {
		// Drop credentials arriving after cancel or completion.
		s.mu.Unlock()
		return
	}
	if harness != a.harness {
		msg := "sign-in returned credential for unexpected harness"
		a.state = apigen.SignInStateFailed
		a.url = nil
		a.detail = &msg
		a.updatedAt = s.now()
		if s.activeByHarness[a.harness] == a.id {
			delete(s.activeByHarness, a.harness)
		}
		delete(s.activeByContID, a.containerID)
		s.mu.Unlock()
		_ = conn.Close(websocket.StatusInternalError, "")
		s.giveUpContainer(a)
		return
	}
	a.storing = true
	s.mu.Unlock()

	putCtx, cancel := context.WithTimeout(context.Background(), putTimeout)
	err := s.putCredential(putCtx, a.harness, body)
	cancel()

	s.mu.Lock()
	a.storing = false
	if a.cancelled {
		// Cancelled while PUT was in flight: keep CANCELLED state.
		s.mu.Unlock()
		_ = conn.Close(websocket.StatusNormalClosure, "")
		s.giveUpContainer(a)
		return
	}
	if err != nil {
		msg := "could not store login in qits-egress"
		a.state = apigen.SignInStateFailed
		a.url = nil
		a.detail = &msg
		a.updatedAt = s.now()
		if s.activeByHarness[a.harness] == a.id {
			delete(s.activeByHarness, a.harness)
		}
		delete(s.activeByContID, a.containerID)
		s.mu.Unlock()
		s.log().Warn("sign-in credential hand-over failed", "signInId", a.id, "harness", a.harness)
		_ = conn.Close(websocket.StatusInternalError, "")
		s.giveUpContainer(a)
		return
	}
	a.state = apigen.SignInStateCompleted
	a.url = nil
	a.detail = nil
	a.updatedAt = s.now()
	if s.activeByHarness[a.harness] == a.id {
		delete(s.activeByHarness, a.harness)
	}
	delete(s.activeByContID, a.containerID)
	onStored := s.OnLoginStored
	s.mu.Unlock()

	s.log().Info("sign-in credential stored in qits-egress", "signInId", a.id, "harness", a.harness)
	// Close with 1000 only once qits-egress accepted the login.
	_ = conn.Close(websocket.StatusNormalClosure, "")
	s.giveUpContainer(a)
	if onStored != nil {
		go func() {
			bg, done := context.WithTimeout(context.Background(), 15*time.Second)
			defer done()
			onStored(bg)
		}()
	}
}

func (s *Service) putCredential(ctx context.Context, harness string, body json.RawMessage) error {
	if s.Egress == nil {
		return ErrNoNode
	}
	switch harness {
	case "claude":
		return s.Egress.PutClaudeCredential(ctx, body)
	case "agy":
		return s.Egress.PutAgyCredential(ctx, body)
	default:
		return ErrInvalidHarness
	}
}
