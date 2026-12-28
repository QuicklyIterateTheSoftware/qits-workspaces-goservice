package agents

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
)

func isNoRows(err error) bool { return errors.Is(err, pgx.ErrNoRows) }

func asPg(err error, target **pgconn.PgError) bool { return errors.As(err, target) }

func trimSpace(s string) string { return strings.TrimSpace(s) }

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// The refusals the API answers as they are (lifecycle.Refusal: status, code
// and message), as Java's NotFound, BadRequest, Conflict and Forbidden
// exceptions and its DomainException.
func notFound(msg string) error {
	return &lifecycle.Refusal{Status: http.StatusNotFound, Message: msg}
}

func badRequest(msg string) error {
	return &lifecycle.Refusal{Status: http.StatusBadRequest, Message: msg}
}

func conflict(code, msg string) error {
	return &lifecycle.Refusal{Status: http.StatusConflict, Code: code, Message: msg}
}

func forbidden(msg string) error {
	return &lifecycle.Refusal{Status: http.StatusForbidden, Message: msg}
}

// The refusal codes.
const (
	CodeRemoved          = "AGENT_REMOVED"
	CodeNotStarted       = "AGENT_NOT_STARTED"
	CodeNotRunning       = "AGENT_NOT_RUNNING"
	CodeNotInterruptible = "AGENT_NOT_INTERRUPTIBLE"
	CodeUnreachable      = "AGENT_DAEMON_UNREACHABLE"
	CodeBusy             = "AGENT_BUSY"
	CodeHoldsOtherItems  = "AGENT_HOLDS_OTHER_ITEMS"
	CodeLeftoverWork     = "AGENT_HAS_LEFTOVER_WORK"
	// CodeOtherRepository: the work item's agent works in another repository
	// than the dispatch names (qits-3344 review; Java answers that agent).
	CodeOtherRepository = "AGENT_IN_OTHER_REPOSITORY"
	// CodeStandingAgent: refusing to discard an active standing agent without force=true.
	CodeStandingAgent = "STANDING_AGENT"
	// CodeNoToken: a token renewal of an agent that holds no token (qits-4742).
	CodeNoToken = "AGENT_NO_TOKEN"
	// CodeTokenChanged: the agent's token changed while a renewal minted its new one.
	CodeTokenChanged = "AGENT_TOKEN_CHANGED"
	// CodeTokenUnavailable: qits-idp did not mint a renewal's token (502).
	CodeTokenUnavailable = "AGENT_TOKEN_UNAVAILABLE"
)

// cut keeps the first n characters of s.
func cut(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

// bounded is Java AgentWaits.bounded: s, or its first max-1 characters and an
// ellipsis.
func bounded(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max-1]) + "…"
}

// The item statuses the machinery reads (D4, qits-1276, qits-1460).
var (
	closingStatuses         = map[string]bool{"VERIFIED": true, "DONE": true, "DROPPED": true}
	releasedClosingStatuses = []string{"DONE", "VERIFIED"}
	betweenPhases           = map[string]bool{"REFINED": true, "READY_FOR_DEV": true, "IMPLEMENTED": true}
)

const dropped = "DROPPED"

func isClosed(status *string) bool {
	return status != nil && closingStatuses[strings.ToUpper(*status)]
}

func isBetweenPhases(status *string) bool {
	return status != nil && betweenPhases[strings.ToUpper(*status)]
}

func isDropped(status *string) bool {
	return status != nil && strings.EqualFold(*status, dropped)
}

func isReleasedClosing(status *string) bool {
	if status == nil {
		return false
	}
	u := strings.ToUpper(*status)
	return u == "DONE" || u == "VERIFIED"
}
