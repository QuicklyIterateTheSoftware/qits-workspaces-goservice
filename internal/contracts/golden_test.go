package contracts_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/contracts"
)

// The golden masters are the Java service's (golden-masters/, contracts.golden-masters in
// .config/qits/release.yml), recorded with the Java recorder's Freezer, whose rules are its own:
// a UUID already in frozen form (00000000-0000-4000-8000-…) stays as it is, so a consumer can
// join the recordings of two providers, and any other becomes 00000000-0000-4000-8000-0000000001NN
// by first appearance. contracts.CheckGoldenMasters freezes as qits-projects' recorder does (every
// UUID renumbered, commit shas too), which would rewrite the fixtures' ids, so the replay is here:
// each recorded request, with its caller, against the provider in its state, the answer frozen
// as the Java Freezer freezes it and compared with the committed file, key order included.
// A workspace row id becomes its place in the state's write order, a row the call made the next
// number. A value Java replaced with a fixed one before freezing (the index's frozen.strings)
// compares as present or null.

// goldenOp is one recorded interaction of the index.
type goldenOp struct {
	OperationID string            `json:"operationId"`
	Method      string            `json:"method"`
	Path        string            `json:"path"`
	Query       map[string]any    `json:"query"`
	Headers     map[string]string `json:"headers"`
	Body        json.RawMessage   `json:"body"`
	BodyBase64  []byte            `json:"bodyBase64"` // a binary body, of ContentType
	ContentType string            `json:"contentType"`
	CallerRole  *string           `json:"callerRole"`
	Status      int               `json:"status"`
	File        *string           `json:"file"`
	Frozen      struct {
		Strings        []string `json:"strings"`
		ListFilteredTo *string  `json:"listFilteredTo"`
	} `json:"frozen"`
}

// TestGoldenMasters replays golden-masters/, the Java service's set, which the consumers write
// their pacts against.
func TestGoldenMasters(t *testing.T) {
	root := contracts.RepositoryRoot(".")
	decl, err := contracts.ReadDeclaration(root)
	if err != nil {
		t.Fatal(err)
	}
	if decl.GoldenMasters == "" {
		t.Fatal(".config/qits/release.yml declares no contracts.golden-masters")
	}
	dir := filepath.Join(root, decl.GoldenMasters)
	raw, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	var index struct {
		States []struct {
			Name       string            `json:"name"`
			Slug       string            `json:"slug"`
			Params     map[string]string `json:"params"`
			Operations []goldenOp        `json:"operations"`
		} `json:"states"`
	}
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatal(err)
	}
	p := newFront(t)
	named := map[string]bool{"index.json": true}
	n := 0
	for _, state := range index.States {
		for _, op := range state.Operations {
			n++
			if op.File != nil {
				named[*op.File] = true
			}
			t.Run(state.Slug+"/"+op.OperationID, func(t *testing.T) {
				params, err := p.setUp(t, state.Name)
				if err != nil {
					t.Fatal(err)
				}
				replay(t, p, dir, state.Name, stringParams(params), op)
			})
		}
	}
	if n == 0 {
		t.Fatal("the index records no interaction")
	}
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		if !named[filepath.ToSlash(rel)] {
			t.Errorf("%s is a golden master no interaction of the index records", rel)
		}
		return nil
	})
	t.Logf("%d recorded interactions replayed", n)
}

var templateParam = regexp.MustCompile(`\{([A-Za-z0-9_]+)\}`)

func stringParams(params map[string]any) map[string]string {
	out := map[string]string{}
	for k, v := range params {
		out[k] = fmt.Sprint(v)
	}
	return out
}

func replay(t *testing.T, p *front, dir, state string, params map[string]string, op goldenOp) {
	t.Helper()
	expand := func(s string) string {
		return templateParam.ReplaceAllStringFunc(s, func(m string) string {
			v, ok := params[m[1:len(m)-1]]
			if !ok {
				t.Fatalf("%s names %s, which the state %q does not hold", s, m, state)
			}
			return v
		})
	}
	target := p.url + expand(op.Path)
	if len(op.Query) > 0 {
		q := url.Values{}
		for name, v := range op.Query {
			switch v := v.(type) {
			case []any:
				for _, e := range v {
					q.Add(name, expand(fmt.Sprint(e)))
				}
			default:
				q.Add(name, expand(fmt.Sprint(v)))
			}
		}
		target += "?" + q.Encode()
	}
	var body io.Reader
	if len(op.Body) > 0 && string(op.Body) != "null" {
		body = strings.NewReader(expand(string(op.Body)))
	}
	if op.BodyBase64 != nil {
		body = bytes.NewReader(op.BodyBase64)
	}
	req, err := http.NewRequestWithContext(t.Context(), op.Method, target, body)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if op.ContentType != "" {
		req.Header.Set("Content-Type", op.ContentType)
	}
	// The caller: a project agent's own token (its Authorization param), an agent's credential
	// (callerRole qits:agent), else the consumers' caller.
	switch {
	case op.Headers["Authorization"] != "":
		req.Header.Set("Authorization", "Bearer "+p.projectAgent)
	case op.CallerRole != nil && *op.CallerRole == "qits:agent":
		req.Header.Set("Authorization", "Bearer "+p.agent)
	case op.CallerRole != nil:
		t.Fatalf("no bearer for the caller role %s", *op.CallerRole)
	case strings.HasPrefix(op.Path, adhocAPI):
		req.Header.Set("Authorization", "Bearer "+p.person)
	default:
		req.Header.Set("Authorization", "Bearer "+p.consumer)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	answer, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != op.Status {
		t.Fatalf("%s %s in the state %q answered %d, the golden master records %d: %s", op.Method, op.Path, state,
			res.StatusCode, op.Status, answer)
	}
	if op.File == nil {
		if len(bytes.TrimSpace(answer)) != 0 {
			t.Fatalf("%s answered a body the golden master records none of: %s", op.OperationID, answer)
		}
		return
	}
	committed, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(*op.File)))
	if err != nil {
		t.Fatal(err)
	}
	got := decodeOrdered(t, answer)
	if op.Frozen.ListFilteredTo != nil {
		got = filterTo(t, got, *op.Frozen.ListFilteredTo, params)
	}
	got = newJavaFreezer(p.rows).freeze(got, "")
	want := decodeOrdered(t, committed)
	for _, path := range op.Frozen.Strings {
		got, want = markAt(got, segments(path)), markAt(want, segments(path))
	}
	if g, w := render(got), render(want); g != w {
		t.Fatalf("%s in the state %q answered, frozen:\n%s\nthe golden master %s records:\n%s", op.OperationID, state, g, *op.File, w)
	}
}

// ordered is a JSON object with its keys in their order.
type ordered struct {
	keys []string
	vals map[string]any
}

func decodeOrdered(t *testing.T, raw []byte) any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	v, err := decodeValue(dec)
	if err != nil {
		t.Fatalf("no JSON (%v): %s", err, raw)
	}
	return v
}

func decodeValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch d := tok.(type) {
	case json.Delim:
		if d == '[' {
			list := []any{}
			for dec.More() {
				v, err := decodeValue(dec)
				if err != nil {
					return nil, err
				}
				list = append(list, v)
			}
			_, err := dec.Token()
			return list, err
		}
		o := &ordered{vals: map[string]any{}}
		for dec.More() {
			k, err := dec.Token()
			if err != nil {
				return nil, err
			}
			v, err := decodeValue(dec)
			if err != nil {
				return nil, err
			}
			o.keys = append(o.keys, k.(string))
			o.vals[k.(string)] = v
		}
		_, err := dec.Token()
		return o, err
	}
	return tok, nil
}

// render is v as indented JSON, keys in order.
func render(v any) string {
	var b strings.Builder
	var walk func(v any, indent string)
	walk = func(v any, indent string) {
		switch t := v.(type) {
		case *ordered:
			if len(t.keys) == 0 {
				b.WriteString("{}")
				return
			}
			b.WriteString("{\n")
			for i, k := range t.keys {
				kb, _ := json.Marshal(k)
				b.WriteString(indent + "  " + string(kb) + ": ")
				walk(t.vals[k], indent+"  ")
				if i < len(t.keys)-1 {
					b.WriteString(",")
				}
				b.WriteString("\n")
			}
			b.WriteString(indent + "}")
		case []any:
			if len(t) == 0 {
				b.WriteString("[]")
				return
			}
			b.WriteString("[\n")
			for i, e := range t {
				b.WriteString(indent + "  ")
				walk(e, indent+"  ")
				if i < len(t)-1 {
					b.WriteString(",")
				}
				b.WriteString("\n")
			}
			b.WriteString(indent + "]")
		default:
			raw, _ := json.Marshal(t)
			b.Write(raw)
		}
	}
	walk(v, "")
	return b.String()
}

var (
	uuidPattern    = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
	frozenUUID     = regexp.MustCompile(`^00000000-0000-4000-8000-[0-9a-f]{12}$`)
	instantPattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}(:\d{2}(\.\d+)?)?(Z|[+-]\d{2}:\d{2})$`)
)

// javaFreezer is the Java recorder's Freezer (qits-workspaces-service contracts/Freezer): every
// instant becomes 2026-01-01T00:00:00Z; a UUID in frozen form stays, any other becomes
// 00000000-0000-4000-8000-0000000001NN by first appearance, inside text too; a workspace row id
// (a number in id, workspaceRowId or workspaceId, or in a workspaceIds list) becomes its place in
// the state's write order, one not written by the state the next number at its first appearance.
type javaFreezer struct {
	ids  map[string]string
	rows map[string]int
}

func newJavaFreezer(writeOrder []int64) *javaFreezer {
	f := &javaFreezer{ids: map[string]string{}, rows: map[string]int{}}
	for i, id := range writeOrder {
		f.rows[fmt.Sprint(id)] = i + 1
	}
	return f
}

var rowIDFields = map[string]bool{"id": true, "workspaceRowId": true, "workspaceId": true, "workspaceIds": true}

func (f *javaFreezer) freeze(v any, field string) any {
	switch t := v.(type) {
	case json.Number:
		if !rowIDFields[field] {
			return t
		}
		if _, err := t.Int64(); err != nil {
			return t
		}
		if _, ok := f.rows[t.String()]; !ok {
			f.rows[t.String()] = len(f.rows) + 1
		}
		return json.Number(fmt.Sprint(f.rows[t.String()]))
	case string:
		if instantPattern.MatchString(t) {
			return "2026-01-01T00:00:00Z"
		}
		return uuidPattern.ReplaceAllStringFunc(t, func(id string) string {
			id = strings.ToLower(id)
			if frozenUUID.MatchString(id) {
				return id
			}
			if _, ok := f.ids[id]; !ok {
				f.ids[id] = fmt.Sprintf("00000000-0000-4000-8000-%012x", 0x100+len(f.ids))
			}
			return f.ids[id]
		})
	case []any:
		element := ""
		if field == "workspaceIds" {
			element = field
		}
		for i := range t {
			t[i] = f.freeze(t[i], element)
		}
	case *ordered:
		for _, k := range t.keys {
			t.vals[k] = f.freeze(t.vals[k], k)
		}
	}
	return v
}

// segments splits a JSONPath ($.a.b[*].c) into keys, "*" for every element of an array.
func segments(path string) []string {
	var out []string
	for _, part := range strings.Split(strings.TrimPrefix(path, "$."), ".") {
		name, rest, _ := strings.Cut(part, "[")
		out = append(out, name)
		for rest != "" {
			out = append(out, "*")
			_, rest, _ = strings.Cut(rest, "[")
		}
	}
	return out
}

// markAt replaces the values at path with a marker; null stays null.
func markAt(v any, path []string) any {
	if len(path) == 0 {
		if v == nil {
			return nil
		}
		return "<fixed by the Java recorder>"
	}
	if path[0] == "*" {
		if list, ok := v.([]any); ok {
			for i := range list {
				list[i] = markAt(list[i], path[1:])
			}
		}
		return v
	}
	if o, ok := v.(*ordered); ok {
		if child, ok := o.vals[path[0]]; ok {
			o.vals[path[0]] = markAt(child, path[1:])
		}
	}
	return v
}

// filterTo keeps, in the array at a $.a.b path, the entries naming one of the state's params:
// the rows the state made, as the Java recorder filtered them.
func filterTo(t *testing.T, v any, path string, params map[string]string) any {
	t.Helper()
	keys := segments(path)
	node := v
	for _, k := range keys[:len(keys)-1] {
		o, ok := node.(*ordered)
		if !ok {
			t.Fatalf("listFilteredTo %s leads to no array", path)
		}
		node = o.vals[k]
	}
	o, ok := node.(*ordered)
	if !ok {
		t.Fatalf("listFilteredTo %s leads to no array", path)
	}
	list, _ := o.vals[keys[len(keys)-1]].([]any)
	values := make([]string, 0, len(params))
	for _, p := range params {
		if p != "" {
			values = append(values, p)
		}
	}
	sort.Strings(values)
	kept := []any{}
	for _, e := range list {
		raw := render(e)
		for _, p := range values {
			if strings.Contains(raw, p) {
				kept = append(kept, e)
				break
			}
		}
	}
	o.vals[keys[len(keys)-1]] = kept
	return v
}
