package daemonhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

// DefaultRequestTimeout bounds one call into a daemon (qits.workspace.agent-dispatch.
// request-timeout-ms).
const DefaultRequestTimeout = 30 * time.Second

// maxAnswer bounds the body of a daemon's answer this client reads; a longer one is Unread.
const maxAnswer = 16 << 20

// Client calls a workspace daemon's own API through its tunnel (DaemonAgentClient's transport).
// The agent tasks (qits-3344, qits-3345) build their per-worktree calls on Do.
type Client struct {
	Tunnels *Tunnels
	// Timeout bounds one call; DefaultRequestTimeout when zero.
	Timeout time.Duration
}

// Request is one call into a daemon.
type Request struct {
	Method string
	// Path is relative to the workspace's daemon base (ContainerBase), such as
	// "agent-worktrees/<agent id>/turn". AgentPath builds the agent ones.
	Path  string
	Query url.Values
	// Body is sent as JSON when not nil.
	Body any
}

// Answer is a daemon's answer.
type Answer struct {
	Status int
	Body   []byte
}

// JSON decodes the answer's body into v.
func (a *Answer) JSON(v any) error { return json.Unmarshal(a.Body, v) }

// Reachable reports whether the workspace's daemon can be called now.
func (c *Client) Reachable(workspaceID int64) bool {
	_, ok := c.Tunnels.capable(workspaceID)
	return ok
}

// segment is one path segment the client may send: never empty, "." or "..", never a "/" or a
// query.
var segment = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)

// Do calls the workspace's daemon. ErrNoTunnel means it is not connected; an *Unread that it
// answered and only the status is known; any other error that it did not answer.
func (c *Client) Do(ctx context.Context, workspaceID int64, req Request) (*Answer, error) {
	for _, s := range strings.Split(req.Path, "/") {
		if !segment.MatchString(s) {
			return nil, fmt.Errorf("daemonhost: not a daemon path: %q", req.Path)
		}
	}
	transport, err := c.Tunnels.Transport(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = DefaultRequestTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var body io.Reader
	if req.Body != nil {
		b, err := json.Marshal(req.Body)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	u := url.URL{Scheme: "http", Host: DaemonAPIAuthority,
		Path: ContainerBase(workspaceID) + req.Path, RawQuery: req.Query.Encode()}
	hreq, err := http.NewRequestWithContext(ctx, req.Method, u.String(), body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		hreq.Header.Set("Content-Type", "application/json")
	}
	res, err := transport.RoundTrip(hreq)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer+1))
	if err == nil && len(b) > maxAnswer {
		err = ErrTooLarge
	}
	if err != nil {
		return nil, &Unread{Method: req.Method, Path: req.Path, Status: res.StatusCode, Err: err}
	}
	return &Answer{Status: res.StatusCode, Body: b}, nil
}

// The daemon's per-agent verbs under agent-worktrees/<agent id>/.
const (
	VerbCleanupCheck = "cleanup-check"
	VerbEntity       = "entity"
	VerbInterrupt    = "interrupt"
	VerbSessionFiles = "session-files"
	VerbSessionName  = "session-name"
	VerbTurn         = "turn"
	VerbYield        = "yield"
	// VerbClearGoal ends the goal that the platform gave (qits-5771).
	VerbClearGoal = "clear-goal"
	// VerbYieldIdle is VerbYield for a harness at rest alone (qits-5513).
	VerbYieldIdle = "yield-idle"
	// VerbProjects makes the agent's worktrees in further projects (qits-5430).
	VerbProjects = "projects"
)

// AgentWorktrees is the daemon's collection of agent worktrees (POST starts one).
const AgentWorktrees = "agent-worktrees"

// AgentPath is the daemon path of an agent's worktree, or of one of its verbs when verb is set.
func AgentPath(agentID uuid.UUID, verb string) string {
	p := AgentWorktrees + "/" + agentID.String()
	if verb != "" {
		p += "/" + verb
	}
	return p
}

// Outcome is what a call to a daemon came to (AgentDaemon.Outcome).
type Outcome string

const (
	OutcomeOK           Outcome = "OK"
	OutcomeUnreachable  Outcome = "UNREACHABLE"
	OutcomeUnknownAgent Outcome = "UNKNOWN_AGENT"
	OutcomeRefused      Outcome = "REFUSED"
	OutcomeBusy         Outcome = "BUSY"
)

// The codes of a daemon's 404 about an agent (qits-4385). Daemons before it send only a message.
const (
	// codeNoSuchAgent: the daemon holds no worktree and no standing record of the agent.
	codeNoSuchAgent = "NO_SUCH_AGENT"
	// codeAgentNotStarted: the daemon has not started the agent since it came up. The agent's
	// worktrees may be there all the same, with unsaved work.
	codeAgentNotStarted = "AGENT_NOT_STARTED"
)

// notStarted is what a daemon says of an agent it holds no worktree or no launch of.
var notStarted = regexp.MustCompile(`^Agent \S+ is not started in this workspace\b`)

// missingAgent reads a 404 about an agent: its code, and whether, without a code, its message is one of
// the daemon's two for it. A code is believed before the message.
func missingAgent(a *Answer) (code string, said bool) {
	if a == nil || a.Status != http.StatusNotFound {
		return "", false
	}
	var e struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if json.Unmarshal(a.Body, &e) != nil {
		return "", false
	}
	return e.Code, e.Code == "" && (e.Message == "No such agent" || notStarted.MatchString(e.Message))
}

// UnknownAgent tells whether an answer says the daemon cannot act on the agent: it holds nothing of it,
// or has not started it. That is no word on its worktrees: AgentGone is. Any other 404 (no such
// endpoint, a proxy's) says nothing of the agent (qits-4382).
func UnknownAgent(a *Answer) bool {
	code, said := missingAgent(a)
	return said || code == codeNoSuchAgent || code == codeAgentNotStarted
}

// AgentGone tells whether an answer to a cleanup check or a removal says the daemon holds nothing of the
// agent, so nothing can be lost with it. AGENT_NOT_STARTED never does. A daemon that sends no code says
// "Agent <id> is not started in this workspace" for both; to these two calls, and to these only, every
// released one, the Java one too, says it after it found no worktree and no standing record on disk.
// Never ask this of a turn, an entity or an interrupt: there the sentence is only about the launch.
func AgentGone(a *Answer) bool {
	code, said := missingAgent(a)
	return said || code == codeNoSuchAgent
}

// OutcomeOf reads an answer, close to DaemonAgentClient.outcomeOf: no answer, a 5xx or a 404 that
// does not name the agent is unreachable, 2xx OK, UnknownAgent's 404 an unknown agent, anything else
// a refusal. An unread 2xx is OK too: the
// daemon did what was asked, and doing it again would say a turn twice. A caller that needs the
// body looks at err itself.
func OutcomeOf(a *Answer, err error) Outcome {
	var unread *Unread
	switch {
	case errors.As(err, &unread) && unread.Done():
		return OutcomeOK
	case err != nil || a == nil || a.Status >= 500:
		return OutcomeUnreachable
	case a.Status >= 200 && a.Status < 300:
		return OutcomeOK
	case UnknownAgent(a):
		return OutcomeUnknownAgent
	case a.Status == http.StatusNotFound:
		return OutcomeUnreachable
	}
	return OutcomeRefused
}

// ErrTooLarge is why an answer longer than the client reads is Unread.
var ErrTooLarge = fmt.Errorf("it is over the limit of %d bytes", maxAnswer)

// Unread is an answer whose status arrived and whose body could not be read whole. None of the
// body is passed on; the status is what the daemon did.
type Unread struct {
	Method, Path string
	Status       int
	Err          error
}

func (e *Unread) Error() string {
	return fmt.Sprintf("the daemon's answer %d to %s %s could not be read: %v", e.Status, e.Method, e.Path, e.Err)
}

func (e *Unread) Unwrap() error { return e.Err }

// Done tells whether the daemon said it did what was asked.
func (e *Unread) Done() bool { return e.Status >= 200 && e.Status < 300 }
