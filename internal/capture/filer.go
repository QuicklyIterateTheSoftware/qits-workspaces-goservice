package capture

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/calls"
)

// WorkFiler files a captured page as an IMPROVEMENT ticket at qits-projects
// (POST /projects/api/work), with the service's own bearer (Java
// HttpWorkFiler).
type WorkFiler struct {
	// URL is qits-projects' origin.
	URL string
	// HTTP sends with the service's bearer (httpx.NewClient).
	HTTP *http.Client
}

// createWork is qits-projects' createWork body for a ticket.
type createWork struct {
	Archetype  string `json:"archetype"`
	Project    string `json:"project"`
	Title      string `json:"title"`
	Impetus    string `json:"impetus"`
	TicketType string `json:"ticketType"`
}

// maxAnswer bounds what is read of qits-projects' answer.
const maxAnswer = 1 << 20

// File files the ticket. Any answer but a 2xx naming the ticket is an error,
// and nothing is filed by this service.
func (f *WorkFiler) File(ctx context.Context, projectID, title, impetus string) (Filed, error) {
	body, err := json.Marshal(createWork{Archetype: "TICKET", Project: projectID, Title: title, Impetus: impetus,
		TicketType: "IMPROVEMENT"})
	if err != nil {
		return Filed{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(f.URL, "/")+"/projects/api/work",
		bytes.NewReader(body))
	if err != nil {
		return Filed{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	hc := f.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	res, err := hc.Do(req)
	if err != nil {
		return Filed{}, fmt.Errorf("qits-projects could not be asked: %w", err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, maxAnswer))
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return Filed{}, fmt.Errorf("qits-projects answered %d: %s", res.StatusCode, reasonIn(raw))
	}
	var out Filed
	if err := json.Unmarshal(raw, &out); err != nil || strings.TrimSpace(out.QualifiedID) == "" {
		return Filed{}, errors.New("qits-projects filed the ticket without naming it")
	}
	return out, nil
}

// reasonIn is why qits-projects refused, for the log: the message of its answer, else the start of the answer.
func reasonIn(raw []byte) string {
	var said struct {
		Message string `json:"message"`
	}
	why := string(raw)
	if json.Unmarshal(raw, &said) == nil && said.Message != "" {
		why = said.Message
	}
	return strings.ToValidUTF8(calls.Cut(strings.TrimSpace(why), 300), "")
}
