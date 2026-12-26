// Package calls is how the service reads the calls and refuses in the answers
// openapigen generates from docs/openapi.yml (qits-4859).
package calls

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"

	"qits.wohlben.eu/qits-integrations-golib/apicall"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/enum"
)

// Refused is an error that is an answer: its status, and what the body says.
type Refused interface {
	error
	Answer() (status int, body apigen.APIError)
}

// Refusal is a Refused of its own, for what a handler refuses itself.
type Refusal struct {
	Status  int
	Message string
}

func (r *Refusal) Error() string { return r.Message }

// Answer implements Refused.
func (r *Refusal) Answer() (int, apigen.APIError) {
	return r.Status, apigen.APIError{Message: r.Message}
}

// Refuse is a Refusal.
func Refuse(status int, message string) error { return &Refusal{Status: status, Message: message} }

// Refusals are an operation's answers for the statuses a Refused may have.
type Refusals[A any] map[int]func(apigen.APIError) A

// Of is the answer of an operation that ended in err. A status
// docs/openapi.yml does not have for the operation is a 500: it has to name it
// first.
func (rs Refusals[A]) Of(answer A, err error) (A, error) {
	var refused Refused
	if errors.As(err, &refused) {
		if status, body := refused.Answer(); rs[status] != nil {
			return rs[status](body), nil
		}
	}
	return answer, err
}

// failure is the body of a 500: it names nothing internal.
var failure = apigen.APIError{Message: "The request could not be completed."}

// Failed is the 500 for an error that is no answer. Its detail goes to the
// log, under message; at debug when the caller left, as nothing is wrong here
// then (qits-4800).
func Failed(log *slog.Logger, message string) func(r *http.Request, err error) any {
	if log == nil {
		log = slog.Default()
	}
	return func(r *http.Request, err error) any {
		level := slog.LevelError
		if httpx.CallerGone(r, err) {
			level = slog.LevelDebug
		}
		log.Log(r.Context(), level, message, "path", r.URL.Path, "error", err)
		return failure
	}
}

// Fail answers an operation that writes its own answer and ended in err.
func Fail(w http.ResponseWriter, r *http.Request, failed func(*http.Request, error) any, err error) {
	var refused Refused
	if errors.As(err, &refused) {
		status, body := refused.Answer()
		Write(w, status, body)
		return
	}
	Write(w, http.StatusInternalServerError, failed(r, err))
}

// Write writes v as a JSON answer with status.
func Write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// --- bodies ------------------------------------------------------------------

// MaxBody bounds a request body.
const MaxBody = 1 << 20

// Bodies is how a package refuses a body it cannot read.
type Bodies struct {
	// Max bounds the body; MaxBody when zero.
	Max int64
	// None refuses a call without a body. When empty such a body is one
	// without members.
	None string
	// Invalid is the refusal of one that is no JSON of its shape.
	Invalid func(err error) string
}

// Body reads a call's body, whose Body function read is.
func Body[T any](b Bodies, read func(limit int64) (T, error)) (T, error) {
	limit := b.Max
	if limit == 0 {
		limit = MaxBody
	}
	v, err := read(limit)
	var tooLarge *http.MaxBytesError
	var syntax *json.SyntaxError
	var wrong *json.UnmarshalTypeError
	switch {
	case err == nil, errors.Is(err, io.EOF) && b.None == "":
		return v, nil
	case errors.Is(err, io.EOF):
		return v, Refuse(http.StatusBadRequest, b.None)
	case errors.As(err, &tooLarge):
		return v, Refuse(http.StatusRequestEntityTooLarge, "The request body is too large.")
	case errors.As(err, &wrong):
		return v, Refuse(http.StatusBadRequest, b.Invalid(shown(wrong)))
	case errors.As(err, &syntax):
		return v, Refuse(http.StatusBadRequest, b.Invalid(err))
	}
	return v, Refuse(http.StatusBadRequest, "The request body could not be read.")
}

// OptionalBody is Body for one the document does not require.
func OptionalBody[T any](b Bodies, read func(limit int64) (*T, error)) (T, error) {
	return Body(b, func(limit int64) (T, error) {
		v, err := read(limit)
		return enum.Or(v), err
	})
}

// Saying is a Bodies' Invalid that says one text for every body.
func Saying(message string) func(error) string { return func(error) string { return message } }

// Member is the member name of a body, read as T; nil when it is absent or
// null. docs/openapi.yml leaves such a member open where its operation refuses
// it in its own words. in is the name of the body in the message.
func Member[T any](b Bodies, raw json.RawMessage, in, name string) (*T, error) {
	if raw == nil || string(raw) == "null" {
		return nil, nil
	}
	var v T
	var wrong *json.UnmarshalTypeError
	if err := json.Unmarshal(raw, &v); errors.As(err, &wrong) {
		wrong.Struct, wrong.Field = in, strings.TrimSuffix(name+"."+wrong.Field, ".")
		return nil, Refuse(http.StatusBadRequest, b.Invalid(shown(wrong)))
	}
	return &v, nil
}

// bodyNames are the names callers know the bodies by, from the message of a
// member of another type.
var bodyNames = map[string]string{
	"CreateAgentRequest": "agentapi.createRequest", "DispatchAgentRequest": "agentapi.dispatchRequest",
	"CreateAdhocAgentRequest": "agentapi.adhocCreateRequest", "AddAttachmentRequest": "sessionapi.imageBody",
	"ProjectAgents": "agents.ProjectAgents", "ProjectAgent": "agents.ProjectAgent", "ProjectAgentToken": "agents.ProjectAgentToken",
	// These had no name.
	"DiscardAgentRequest": "", "PromptAgentRequest": "", "RenewAgentTokenRequest": "", "DeliverTurnRequest": "",
	"MarkBlockedRequest": "", "MarkEntityRequest": "", "DiscardWorkspaceRequest": "", "SavePromptDraftRequest": "",
}

func shown(wrong *json.UnmarshalTypeError) error {
	text := wrong.Error()
	if known, ok := bodyNames[wrong.Struct]; ok {
		_, name, _ := strings.Cut(known, ".")
		text = strings.Replace(text, " "+wrong.Struct+".", " "+name+".", 1)
	}
	return errors.New(goType.ReplaceAllStringFunc(text, func(t string) string {
		if known := bodyNames[strings.TrimPrefix(t, "apigen.")]; known != "" {
			return known
		}
		return t
	}))
}

var goType = regexp.MustCompile(`apigen\.\w+`)

// Cut bounds a caller's text that a message echoes.
func Cut(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// NoWorkspace is the 404 for a path parameter that names no workspace row; err
// is what the call said of it.
func NoWorkspace(err error) error {
	raw := ""
	var wrong *apicall.ParameterError
	if errors.As(err, &wrong) {
		raw = wrong.Value
	}
	return Refuse(http.StatusNotFound, "Workspace not found: "+Cut(raw, 64))
}

// --- the request behind a call -----------------------------------------------

type requestKey struct{}

// WithRequest is r with itself in its context, for Header, QueryText and PathText.
func WithRequest(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), requestKey{}, r))
}

// Header is the request header name, "" when it was not sent.
func Header(ctx context.Context, name string) string {
	if r, _ := ctx.Value(requestKey{}).(*http.Request); r != nil {
		return r.Header.Get(name)
	}
	return ""
}

// QueryText is the query parameter name as it was sent, "" when it was not:
// for one whose operation tells what it refuses in its own words.
func QueryText(ctx context.Context, name string) string {
	if r, _ := ctx.Value(requestKey{}).(*http.Request); r != nil {
		return r.URL.Query().Get(name)
	}
	return ""
}

// PathText is the path parameter name as it was sent, for a message.
func PathText(ctx context.Context, name string) string {
	if r, _ := ctx.Value(requestKey{}).(*http.Request); r != nil {
		return r.PathValue(name)
	}
	return ""
}
