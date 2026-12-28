package refs

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"

	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/app"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

type kind int

const (
	agent kind = iota
	work
	project
	repository
	// named is a work item whose agents are looked for: Resolver.Named.
	named
	// projectSlug is a project that is matched by its slug, as events and deliveries name it.
	projectSlug
)

// fields are the ids of one route, by where they are. A query field holds one id, and only its first
// value counts, unless the route takes lists.
type fields struct {
	path, query, body map[string]kind
	lists             bool
}

// maxNames bounds the readable ids of one request: each costs a lookup. Technical ids cost none.
const maxNames = 50

const prefix = "/workspaces/api"

// agentSubtree is the agent proxy: /workspaces/agent/<agent>/….
const agentSubtree = "/workspaces/agent/"

// projectQuery narrows a repository's name to one project.
const projectQuery = "project"

// routes are the ids beside an agent's own, which fieldsOf finds in the path.
var routes = map[string]fields{
	"GET " + prefix + "/agents":                      {query: map[string]kind{"workId": named, "projectId": project}},
	"POST " + prefix + "/agents":                     {body: map[string]kind{"workId": work, "repositoryId": repository}},
	"POST " + prefix + "/agent-dispatches":           {body: map[string]kind{"workId": work, "ticketId": work, "epicId": work, "repositoryId": repository}},
	"POST " + prefix + "/agent-dispatches/delivery":  {body: map[string]kind{"workId": named}},
	"POST " + prefix + "/agent-dispatches/blocked":   {body: map[string]kind{"workId": named}},
	"POST " + prefix + "/agent-dispatches/entity":    {body: map[string]kind{"workId": named}},
	"GET " + prefix + "/agent-dispatches/references": {query: map[string]kind{"workId": named, "ticketId": named, "epicId": named}, lists: true},
	"GET " + prefix + "/workspaces":                  {query: map[string]kind{"repositoryId": repository, projectQuery: projectSlug}},
	"GET " + prefix + "/history":                     {query: map[string]kind{"repositoryId": repository}},
	"POST " + prefix + "/branches/merge":             {query: map[string]kind{"repositoryId": repository}},
	"POST " + prefix + "/branches/cleanup":           {query: map[string]kind{"repositoryId": repository}},
	"POST " + prefix + "/branches/resolution":        {query: map[string]kind{"repositoryId": repository}},
	"POST " + prefix + "/waits":                      {body: map[string]kind{"agent": agent, "desk": project, "project": projectSlug}},
	"GET " + prefix + "/waits":                       {query: map[string]kind{"agent": agent, "desk": project}},
	"DELETE " + prefix + "/waits/{waitId}":           {query: map[string]kind{"agent": agent, "desk": project}},
}

// ending are the routes after which the agent works on nothing any more: Resolver.endsNoOther.
var ending = map[string]bool{
	"POST " + prefix + "/agents/{id}/stop":    true,
	"POST " + prefix + "/agents/{id}/discard": true,
}

func fieldsOf(pattern string) (fields, bool) {
	f, ok := routes[pattern]
	_, path, _ := strings.Cut(pattern, " ")
	for part, of := range map[string]struct {
		name string
		kind kind
	}{
		prefix + "/agents/{id}":        {"id", agent},
		prefix + "/agents/{agentId}":   {"agentId", agent},
		prefix + "/desks/{projectId}/": {"projectId", project},
		// qits-projects states and reads a project's agents (qits-4851).
		prefix + "/projects/{projectId}/": {"projectId", project},
	} {
		if path == part || strings.HasPrefix(path, strings.TrimSuffix(part, "/")+"/") {
			return fields{path: map[string]kind{of.name: of.kind}}, true
		}
	}
	return f, ok
}

// Wrap resolves the ids of the route pattern before next. A route without one is next itself.
func (r *Resolver) Wrap(pattern string, next http.Handler) http.Handler {
	if pattern == agentSubtree {
		return r.subtree(next)
	}
	f, ok := fieldsOf(pattern)
	if !ok {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ref := req.PathValue("id")
		req, err := r.request(w, req, f)
		if err == nil && ending[pattern] {
			err = r.endsNoOther(req.Context(), ref, req.PathValue("id"))
		}
		if err != nil {
			r.fail(w, req, err)
			return
		}
		next.ServeHTTP(w, req)
	})
}

func (r *Resolver) resolve(ctx context.Context, k kind, project, ref string) (string, error) {
	if strings.TrimSpace(ref) == "" {
		return ref, nil // the handler knows what a missing one means
	}
	ref = strings.TrimSpace(ref)
	switch k {
	case agent:
		return r.Agent(ctx, ref)
	case work:
		return r.Work(ctx, ref)
	case named:
		return r.Named(ctx, ref)
	case repository:
		return r.Repository(ctx, project, ref)
	case projectSlug:
		if r.Projects == nil {
			return ref, nil
		}
		return r.slug(ctx, ref)
	}
	return r.Project(ctx, ref)
}

func (r *Resolver) request(w http.ResponseWriter, req *http.Request, f fields) (*http.Request, error) {
	ctx := req.Context()
	for name, k := range f.path {
		id, err := r.resolve(ctx, k, "", req.PathValue(name))
		if err != nil {
			return req, err
		}
		req.SetPathValue(name, id)
	}
	if len(f.query) > 0 {
		q, changed := req.URL.Query(), false
		type id struct {
			kind kind
			ref  string
		}
		ids := map[id]string{} // each looked up once
		for name, k := range f.query {
			if k == projectSlug && strings.TrimSpace(q.Get("repositoryId")) != "" {
				continue // it narrows the repository's name, and is looked up with it
			}
			if !f.lists && len(q[name]) > 1 {
				q[name], changed = q[name][:1], true
			}
			for _, ref := range q[name] {
				if ref = strings.TrimSpace(ref); ref != "" && (k == projectSlug || k == agent || !isUUID(ref)) { // an agent's may be its item's
					ids[id{k, ref}] = ""
				}
			}
		}
		if len(ids) > maxNames {
			return req, refuse(http.StatusBadRequest, "The request names %d things; at most %d are looked up at once.", len(ids), maxNames)
		}
		if f.lists {
			// An item that is not there has no agent, and matches none. Not asking here leaves the
			// others their answer.
			for n := range ids {
				if n.kind == named {
					ids[n] = workids.RefOf(n.ref, "").String()
				}
			}
		}
		for n, known := range ids {
			if known != "" {
				continue
			}
			found, err := r.resolve(ctx, n.kind, q.Get(projectQuery), n.ref)
			if err != nil {
				return req, err
			}
			ids[n] = found
		}
		for name, k := range f.query {
			for i, ref := range q[name] {
				found := ids[id{k, strings.TrimSpace(ref)}]
				if found == "" { // a technical id, or none
					found = strings.ToLower(strings.TrimSpace(ref))
				}
				if found != ref {
					q[name][i], changed = found, true
				}
			}
		}
		if changed {
			req = withURL(req, func(u *url.URL) { u.RawQuery = q.Encode() })
		}
	}
	if len(f.body) > 0 {
		return req, r.body(req, f.body)
	}
	return req, nil
}

// maxBody bounds the body that is searched for ids; the handler refuses a longer one.
const maxBody = 1 << 20

// body resolves the fields of a JSON object. A body that is none is left to the handler.
func (r *Resolver) body(req *http.Request, kinds map[string]kind) error {
	raw, err := io.ReadAll(io.LimitReader(req.Body, maxBody+1))
	rest := req.Body
	put := func(raw []byte, rest io.Reader) {
		req.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(raw), rest), req.Body}
	}
	if err != nil {
		put(raw, failing{err})
		return nil
	}
	var object map[string]json.RawMessage
	if len(raw) > maxBody || json.Unmarshal(raw, &object) != nil {
		put(raw, rest)
		return nil
	}
	if err := plainKeys(raw, kinds); err != nil {
		return err
	}
	changed := false
	for name, k := range kinds {
		var ref string
		if json.Unmarshal(object[name], &ref) != nil {
			continue
		}
		if name == "workId" && strings.TrimSpace(ref) != "" {
			item, err := r.item(req.Context(), strings.TrimSpace(ref))
			if err != nil {
				return err
			}
			id := cmp.Or(item.ID, item.QualifiedID) // qits-projects need not say the UUID
			if q := workids.Qualified(ref); k == named && q != "" {
				id = q
			}
			if id != ref || (k == named && item.QualifiedID != "") {
				changed = true
				object[name], _ = json.Marshal(id)
				// The item's qualified id names the agent's branch.
				if given := object["entityId"]; item.QualifiedID != "" && (len(given) == 0 || string(given) == "null") {
					object["entityId"], _ = json.Marshal(item.QualifiedID)
				}
			}
			continue
		}
		id, err := r.resolve(req.Context(), k, "", ref)
		if err != nil {
			return err
		}
		if id != ref {
			changed = true
			object[name], _ = json.Marshal(id)
		}
	}
	if changed {
		raw, _ = json.Marshal(object)
		req.ContentLength = int64(len(raw))
	}
	put(raw, rest)
	return nil
}

// plainKeys refuses a body that gives a field the resolver reads twice, or in another case: the
// handler's decoder takes both, so it could act on another value than the one resolved here.
func plainKeys(raw []byte, kinds map[string]kind) error {
	names := []string{"entityId"}
	for name := range kinds {
		names = append(names, name)
	}
	seen := map[string]bool{}
	d := json.NewDecoder(bytes.NewReader(raw))
	if _, err := d.Token(); err != nil { // the opening brace
		return err
	}
	for d.More() {
		token, err := d.Token()
		if err != nil {
			return err
		}
		key, _ := token.(string)
		for _, name := range names {
			if !strings.EqualFold(key, name) {
				continue
			}
			if key != name || seen[name] {
				return refuse(http.StatusBadRequest, "The body must give %s once, spelled so.", name)
			}
			seen[name] = true
		}
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			return err
		}
	}
	return nil
}

type failing struct{ err error }

func (f failing) Read([]byte) (int, error) { return 0, f.err }

// subtree resolves the agent in the first segment of the agent proxy's path.
func (r *Resolver) subtree(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		first, rest, _ := strings.Cut(strings.TrimPrefix(req.URL.EscapedPath(), agentSubtree), "/")
		ref, err := url.PathUnescape(first)
		if err != nil || strings.TrimSpace(ref) == "" || strings.Contains(ref, "/") {
			next.ServeHTTP(w, req)
			return
		}
		id, err := r.Agent(req.Context(), ref)
		if err != nil {
			r.fail(w, req, err)
			return
		}
		if id != first {
			req = withURL(req, func(u *url.URL) {
				u.RawPath = agentSubtree + id + "/" + rest
				u.Path, _ = url.PathUnescape(u.RawPath)
			})
		}
		next.ServeHTTP(w, req)
	})
}

// withURL is req with a changed copy of its URL.
func withURL(req *http.Request, change func(*url.URL)) *http.Request {
	out := new(http.Request)
	*out = *req
	u := *req.URL
	change(&u)
	out.URL = &u
	return out
}

func (r *Resolver) fail(w http.ResponseWriter, req *http.Request, err error) {
	if refused, ok := lifecycle.AsRefusal(err); ok {
		app.JSON(w, refused.Status, app.Problem{Message: refused.Message, Code: refused.Code})
		return
	}
	if httpx.CallerGone(req, err) {
		return
	}
	r.Log.Error("an id could not be resolved", "path", req.URL.Path, "error", err)
	app.JSON(w, http.StatusInternalServerError, app.Problem{Message: "The request could not be completed."})
}
