package lifecycle

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Ad-hoc workspaces (qits-4755) run on their leader's own machine. The row
// lives as every other one does; what differs is here: its lease is ADHOC and
// names the leader as its holder, its container gets no secret another
// workspace shares, and only the leader's own API starts, stops or removes it.

// CodeAdhocWorkspace: a container verb or a scheduler asked for an ad-hoc workspace.
const CodeAdhocWorkspace = "ADHOC_WORKSPACE"

// CodeStillStopping: the leader's machine has not yet said the last container is gone.
const CodeStillStopping = "ADHOC_STILL_STOPPING"

// adhocEndingDeadline is how long a start waits for the last lease to end.
// The leader's machine may be off, so the caller asks again instead.
const adhocEndingDeadline = 5 * time.Second

// ours tells whether a lease's slot type is one this service asks for.
func ours(slotType string) bool {
	return slotType == string(leases.SlotWorkspace) || slotType == string(leases.SlotAdhoc)
}

// requireOnNode is requireActive for the verbs an ad-hoc workspace refuses.
func (s *Service) requireOnNode(ctx context.Context, id int64) (store.Workspace, error) {
	row, err := s.requireActive(ctx, id)
	if err == nil && row.Adhoc {
		return row, &Refusal{Status: http.StatusConflict, Code: CodeAdhocWorkspace, Message: fmt.Sprintf(
			"Workspace %d is an ad-hoc workspace. Its leader manages it with: qits agents adhoc", id)}
	}
	return row, err
}

func (s *Service) requireAdhoc(ctx context.Context, id int64) (store.Workspace, error) {
	row, err := s.requireActive(ctx, id)
	if err == nil && !row.Adhoc {
		return row, notFound("Ad-hoc workspace not found: %d", id)
	}
	return row, err
}

// CreateAdhocSlot opens a workspace led by leader, a person's qits-idp
// subject. admin says that its first agent is an admin agent; agents of either
// kind may join (qits-5390). It does not start: StartAdhoc asks for its lease.
func (s *Service) CreateAdhocSlot(ctx context.Context, repositoryID, leader string, admin bool) (store.Workspace, error) {
	var row store.Workspace
	repo, err := s.requireRepository(ctx, repositoryID)
	if err != nil {
		return row, err
	}
	err = s.tx(ctx, func(q *store.Queries) error {
		var err error
		r := refOf(repo, repositoryID)
		project, name := r.Names()
		row, err = q.InsertAdhocSlot(ctx, store.InsertAdhocSlotParams{RepositoryID: r.RepositoryID, RepositoryProject: project, RepositoryName: name, Leader: leader, AdminAgents: admin, CausationID: causation(ctx)})
		if err != nil {
			return err
		}
		return s.recordEvent(ctx, q, row.ID, apigen.WorkspaceEventTypeCreated.String())
	})
	return row, err
}

// StartAdhoc makes sure an ad-hoc workspace has a lease its leader can claim
// or holds already, and answers the row. A start that got none is refused.
func (s *Service) StartAdhoc(ctx context.Context, id int64) (store.Workspace, error) {
	row, err := s.requireAdhoc(ctx, id)
	if err != nil {
		return row, err
	}
	if _, err := s.beginStart(ctx, row, false); err != nil {
		if r, ok := AsRefusal(err); ok && r.Code == codeTargetTimeout {
			return row, &Refusal{Status: http.StatusConflict, Code: CodeStillStopping, Message: fmt.Sprintf(
				"The last container of workspace %s is still stopping%s. Try again in a moment", row.WorkspaceID, onHost(row))}
		}
		return row, err
	}
	if row, err = s.requireAdhoc(ctx, id); err != nil {
		return row, err
	}
	if row.LeaseID == nil || !live(row.RuntimeStatus) {
		why := deref(row.RuntimeError)
		if why == "" {
			why = "its lease ended at once"
		}
		return row, unavailable(id, "start", why)
	}
	return row, nil
}

// StopAdhoc ends an ad-hoc workspace's lease. Its files stay on the leader's machine.
func (s *Service) StopAdhoc(ctx context.Context, id int64, by string) error {
	row, err := s.requireAdhoc(ctx, id)
	if err != nil {
		return err
	}
	return s.stop(ctx, row, by)
}

// DiscardAdhoc abandons an ad-hoc workspace. Nothing on the leader's machine is touched.
func (s *Service) DiscardAdhoc(ctx context.Context, id int64, result string) error {
	row, err := s.requireAdhoc(ctx, id)
	if err != nil {
		return err
	}
	return s.discard(ctx, row, result)
}

// cutHost keeps a machine's name, which its person chose, to a sane length.
func cutHost(h string) string {
	if r := []rune(h); len(r) > 255 {
		return string(r[:255])
	}
	return h
}

func onHost(row store.Workspace) string {
	if h := deref(row.Host); h != "" {
		return " on " + h
	}
	return ""
}

// newDaemonAPIToken gives the row a fresh secret for its daemon's API.
func (s *Service) newDaemonAPIToken(ctx context.Context, rowID int64) (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(b)
	n, err := s.q.SetWorkspaceDaemonAPIToken(ctx, store.SetWorkspaceDaemonAPITokenParams{ID: rowID, Token: token})
	if err == nil && n == 0 {
		err = errors.New("the workspace is starting already")
	}
	return token, err
}

// forPerson turns a workspace's spec into one for a person's machine: the
// daemon gets the workspace's own secret, its API listens on every address of
// the container so the CLI can publish it, and the agent configuration
// carries no credential. The daemon sends no telemetry from there (qits-5124).
// It names no project: the machine has no session files
// of other projects, and qits-system refuses the key there (qits-4739).
// readable is false when the agent configuration could not be read and was left out.
func forPerson(spec leases.LeaseSpec, daemonAPIToken string) (_ leases.LeaseSpec, readable bool) {
	readable = true
	spec.Project = ""
	delete(spec.Env, envDaemonTelemetry)
	spec.Env["QITS_WORKSPACE_DAEMON_API_TOKEN"] = daemonAPIToken
	spec.Env["QITS_WORKSPACE_DAEMON_API_BIND_ADDRESS"] = "0.0.0.0"
	const doc = "QITS_WORKSPACE_DAEMON_AGENT_CONFIGURATION"
	if raw, ok := spec.Env[doc]; ok {
		if clean := withoutCredentials(raw); clean != "" {
			spec.Env[doc] = clean
		} else {
			delete(spec.Env, doc)
			delete(spec.Env, doc+"_PATH")
			readable = false
		}
	}
	return spec, readable
}

// withoutCredentials is the agent-configuration document without the external
// MCP servers that need a credential: the platform's, not the person's. ""
// when raw is not such a document.
func withoutCredentials(raw string) string {
	var doc map[string]any
	if json.Unmarshal([]byte(raw), &doc) != nil {
		return ""
	}
	surfaces, ok := doc["surfaces"].([]any)
	if !ok && doc["surfaces"] != nil {
		return ""
	}
	for _, v := range surfaces {
		surface, ok := v.(map[string]any)
		if !ok {
			return ""
		}
		servers, ok := surface["externalMcpServers"].([]any)
		if !ok {
			if surface["externalMcpServers"] != nil {
				return ""
			}
			continue
		}
		open := []any{}
		for _, v := range servers {
			server, ok := v.(map[string]any)
			if !ok {
				return ""
			}
			if isBlank(server["headerName"]) && isBlank(server["headerValue"]) {
				open = append(open, server)
			}
		}
		surface["externalMcpServers"] = open
	}
	clean, err := json.Marshal(doc)
	if err != nil {
		return ""
	}
	return string(clean)
}

// isBlank tells whether a JSON value is absent, null or a blank string.
func isBlank(v any) bool {
	if v == nil {
		return true
	}
	s, ok := v.(string)
	return ok && strings.TrimSpace(s) == ""
}
