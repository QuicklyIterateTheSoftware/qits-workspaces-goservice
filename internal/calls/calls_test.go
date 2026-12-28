package calls_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/calls"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
)

// A refusal is an answer only where the operation has its status; any other is
// a 500 that names nothing internal.
func TestRefusals(t *testing.T) {
	has := calls.Refusals[string]{404: func(b apigen.APIError) string { return b.Message + " " + b.Code }}
	refused := fmt.Errorf("wrapped: %w", &lifecycle.Refusal{Status: 404, Code: "GONE", Message: "not there"})
	if got, err := has.Of("", refused); got != "not there GONE" || err != nil {
		t.Errorf("%q %v", got, err)
	}
	for _, err := range []error{calls.Refuse(409, "no"), errors.New("secret")} {
		if _, got := has.Of("", err); got != err {
			t.Errorf("%v became %v", err, got)
		}
	}
}

func TestFailed(t *testing.T) {
	left, leave := context.WithCancel(context.Background())
	leave()
	for level, ctx := range map[string]context.Context{"ERROR": context.Background(), "DEBUG": left} {
		var log bytes.Buffer
		failed := calls.Failed(slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug})), "a read failed")
		body, _ := json.Marshal(failed(httptest.NewRequestWithContext(ctx, "GET", "/x", nil), context.Canceled))
		if string(body) != `{"message":"The request could not be completed."}` || !strings.Contains(log.String(), "level="+level) {
			t.Errorf("%s: %s %s", level, body, log.String())
		}
	}
}

// The texts of a body that is refused name the types its callers know.
func TestBody(t *testing.T) {
	bodies := calls.Bodies{Invalid: func(err error) string { return "bad: " + err.Error() }}
	read := func(raw string) func(int64) (apigen.CreateAdhocAgentRequest, error) {
		return func(int64) (v apigen.CreateAdhocAgentRequest, err error) {
			if raw == "" {
				return v, io.EOF
			}
			err = json.Unmarshal([]byte(raw), &v)
			return v, err
		}
	}
	for raw, want := range map[string]string{
		"": "", "{}": "", "{": "bad: unexpected end of JSON input",
		`{"admin":1}`: "bad: json: cannot unmarshal number into Go struct field adhocCreateRequest.admin of type bool",
		`[]`:          "bad: json: cannot unmarshal array into Go value of type agentapi.adhocCreateRequest",
	} {
		_, err := calls.Body(bodies, read(raw))
		if got := fmt.Sprint(err); want == "" && err != nil || want != "" && got != want {
			t.Errorf("%s: %s", raw, got)
		}
	}
	bodies.None = "none"
	if _, err := calls.Body(bodies, read("")); err == nil || err.Error() != "none" {
		t.Error(err)
	}
	large := func(int64) (int, error) { return 0, &http.MaxBytesError{} }
	var refused calls.Refused
	if _, err := calls.Body(bodies, large); !errors.As(err, &refused) {
		t.Fatal(err)
	} else if status, _ := refused.Answer(); status != http.StatusRequestEntityTooLarge {
		t.Error(status)
	}
	if _, err := calls.Member[string](bodies, json.RawMessage("1"), "CreateAdhocAgentRequest", "harness"); err == nil ||
		err.Error() != "bad: json: cannot unmarshal number into Go struct field adhocCreateRequest.harness of type string" {
		t.Error(err)
	}
}
