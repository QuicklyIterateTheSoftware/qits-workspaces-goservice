// Package selection is qits-eventstream-javalib's event selection in Go: which
// events of one name a consumer wants (Java EventSelection), whether one event
// matches (EventSelectionEvaluator), and the compact text form
// (EventSelectionGrammar). Pure: no state, no IO.
//
// A selection names one event exactly and holds a when: groups ORed,
// conditions in a group ANDed. No groups matches every event of the name. The
// JSON form is the Java record's:
//
//	{"event":"EntityTransitioned",
//	 "when":[[{"path":"entities[].number","op":"exact","value":"qits-123"},
//	          {"path":"entities[].status","op":"exact","value":"VERIFIED"}]]}
//
// A selection read with Parse or built with New is valid: every part and cap
// is checked, and an Error says what is wrong in the Java library's words.
package selection

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf16"
)

// The caps, as in Java.
const (
	MaxGroups       = 16
	MaxConditions   = 8
	MaxPathSegments = 8
	MaxPathLength   = 256
	MaxValueLength  = 1024
	MaxEventLength  = 128
	// MaxJSON bounds the JSON form Parse reads. The caps above keep a valid
	// selection far below it.
	MaxJSON = 256 << 10
)

// Op is a condition's operator.
type Op int

// The operators. Values compare as strings.
const (
	// Exact: the value at the path equals the given string.
	Exact Op = iota + 1
	// Prefix: the value at the path starts with the given string.
	Prefix
	// Exists: the path resolves to a value that is not JSON null.
	Exists
	// Absent: the path does not resolve, or resolves to JSON null. Written
	// as exists: false.
	Absent
)

// Wire is the operator's name on the wire.
func (o Op) Wire() string {
	switch o {
	case Exact:
		return "exact"
	case Prefix:
		return "prefix"
	case Exists:
		return "exists"
	case Absent:
		return "absent"
	}
	return ""
}

// Error is a selection that is not valid, with the reason for the caller.
type Error struct{ Message string }

func (e *Error) Error() string { return e.Message }

func fail(format string, args ...any) error { return &Error{Message: fmt.Sprintf(format, args...)} }

// Condition is one condition on one path. Value is set for Exact and Prefix.
type Condition struct {
	Path  string
	Op    Op
	Value string
}

// Selection is the event name and its groups.
type Selection struct {
	Event string
	When  [][]Condition
}

var (
	eventName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]*$`)
	segment   = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_-]*)(\[])?$`)
)

// javaLen is the length Java's String.length gives: UTF-16 code units.
func javaLen(s string) int { return len(utf16.Encode([]rune(s))) }

// New checks a selection as the Java record's constructor does.
func New(event string, when [][]Condition) (Selection, error) {
	if err := checkEvent(event); err != nil {
		return Selection{}, err
	}
	if len(when) > MaxGroups {
		return Selection{}, fail("the selection has %d groups; the most is %d.", len(when), MaxGroups)
	}
	groups := make([][]Condition, 0, len(when))
	for i, g := range when {
		if len(g) == 0 {
			return Selection{}, fail("group %d is empty; it would match every event. Leave out 'when' for that.", i+1)
		}
		if len(g) > MaxConditions {
			return Selection{}, fail("group %d has %d conditions; the most is %d.", i+1, len(g), MaxConditions)
		}
		for _, c := range g {
			if err := c.check(); err != nil {
				return Selection{}, err
			}
		}
		groups = append(groups, append([]Condition(nil), g...))
	}
	return Selection{Event: event, When: groups}, nil
}

// NewCondition checks one condition as the Java record's constructor does.
func NewCondition(path string, op Op, value string) (Condition, error) {
	c := Condition{Path: path, Op: op, Value: value}
	return c, c.check()
}

func (c Condition) check() error {
	if _, err := Segments(c.Path); err != nil {
		return err
	}
	switch c.Op {
	case Exact, Prefix:
		if c.Op == Prefix && c.Value == "" {
			return fail("'%s' asks prefix with an empty value, which every value has; use exists.", c.Path)
		}
		if javaLen(c.Value) > MaxValueLength {
			return fail("the value for '%s' is longer than %d characters.", c.Path, MaxValueLength)
		}
	case Exists, Absent:
		if c.Value != "" {
			return fail("'%s' asks %s and gives a value; %s takes none.", c.Path, c.Op.Wire(), c.Op.Wire())
		}
	default:
		return fail("'%s' has no operator; use exact, prefix or exists.", c.Path)
	}
	return nil
}

func checkEvent(event string) error {
	if strings.TrimSpace(event) == "" {
		return fail("the selection names no event; give the event's name, for example ReleaseRequestStateChanged.")
	}
	if event == "*" {
		return fail("'*' is not an event name; a selection names one event.")
	}
	if javaLen(event) > MaxEventLength || !eventName.MatchString(event) {
		return fail("'%s' is not an event name; use letters, digits, '_', '-' or '.', at most %d.", event, MaxEventLength)
	}
	return nil
}

// Segments checks a path and returns its segments.
func Segments(path string) ([]string, error) {
	if path == "" {
		return nil, fail("a condition has an empty path; name a payload field, for example status.")
	}
	if javaLen(path) > MaxPathLength {
		return nil, fail("the path '%s…' is longer than %d characters.", javaPrefix(path, 32), MaxPathLength)
	}
	segs := strings.Split(path, ".")
	if len(segs) > MaxPathSegments {
		return nil, fail("the path '%s' has %d segments; the most is %d.", path, len(segs), MaxPathSegments)
	}
	for _, s := range segs {
		if !segment.MatchString(s) {
			return nil, fail("'%s' is not a payload path; write field names joined by dots, with [] after a"+
				" field that holds a list, for example entities[].status.", path)
		}
	}
	return segs, nil
}

// javaPrefix is Java's s.substring(0, n) over UTF-16 code units, never
// splitting a surrogate pair.
func javaPrefix(s string, n int) string {
	units := 0
	for i, r := range s {
		w := 1
		if r >= 0x10000 {
			w = 2
		}
		if units+w > n {
			return s[:i]
		}
		units += w
	}
	return s
}

// Unconditional tells whether every event of the name matches.
func (s Selection) Unconditional() bool { return len(s.When) == 0 }

// wireCondition is a condition as the JSON form writes it.
type wireCondition struct {
	Path  string `json:"path"`
	Op    string `json:"op"`
	Value any    `json:"value"`
}

// JSON is the JSON form, as the Java record writes it.
func (s Selection) JSON() string {
	when := make([][]wireCondition, 0, len(s.When))
	for _, g := range s.When {
		group := make([]wireCondition, 0, len(g))
		for _, c := range g {
			w := wireCondition{Path: c.Path}
			switch c.Op {
			case Exact, Prefix:
				w.Op, w.Value = c.Op.Wire(), c.Value
			case Exists, Absent:
				w.Op, w.Value = Exists.Wire(), c.Op == Exists
			}
			group = append(group, w)
		}
		when = append(when, group)
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(struct {
		Event string            `json:"event"`
		When  [][]wireCondition `json:"when"`
	}{s.Event, when})
	return strings.TrimSuffix(b.String(), "\n")
}

// Parse reads the JSON form. A malformed document or an invalid selection is
// an *Error with the reason.
func Parse(raw []byte) (Selection, error) {
	if len(raw) > MaxJSON {
		return Selection{}, fail("the selection is longer than %d bytes.", MaxJSON)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return Selection{}, fail("the selection is not valid JSON: No content to map due to end-of-input")
	}
	if string(trimmed) == "null" {
		return Selection{}, fail("the selection is empty; give {\"event\": …}.")
	}
	var doc map[string]json.RawMessage
	if err := strictDecode(trimmed, &doc); err != nil {
		return Selection{}, fail("the selection is not valid JSON: %s", err.Error())
	}
	for k := range doc {
		if k != "event" && k != "when" {
			return Selection{}, fail("the selection is not valid JSON: Unrecognized field \"%s\"", k)
		}
	}
	event, err := text(doc["event"])
	if err != nil {
		return Selection{}, fail("the selection is not valid JSON: event: %s", err.Error())
	}
	var rawGroups []json.RawMessage
	if w, ok := doc["when"]; ok && string(bytes.TrimSpace(w)) != "null" {
		if err := json.Unmarshal(w, &rawGroups); err != nil {
			return Selection{}, fail("the selection is not valid JSON: when must be a list of lists of conditions")
		}
	}
	// As Jackson binds it: every condition is built (and checked) before the
	// selection's own checks run.
	when := make([][]Condition, 0, len(rawGroups))
	for gi, rg := range rawGroups {
		var rawConds []json.RawMessage
		if string(bytes.TrimSpace(rg)) != "null" {
			if err := json.Unmarshal(rg, &rawConds); err != nil {
				return Selection{}, fail("the selection is not valid JSON: a group must be a list of conditions")
			}
		}
		group := make([]Condition, 0, len(rawConds))
		for _, rc := range rawConds {
			if isNull(rc) {
				return Selection{}, fail("group %d has an empty condition.", gi+1)
			}
			c, err := conditionFromWire(rc)
			if err != nil {
				return Selection{}, err
			}
			group = append(group, c)
		}
		when = append(when, group)
	}
	return New(event, when)
}

func strictDecode(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return fmt.Errorf("trailing content")
	}
	return nil
}

// text is a JSON scalar as Jackson binds it to a String: a string's text,
// another scalar's literal, null as "".
func text(raw json.RawMessage) (string, error) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || string(t) == "null" {
		return "", nil
	}
	switch t[0] {
	case '"':
		var s string
		err := json.Unmarshal(t, &s)
		return s, err
	case '{', '[':
		return "", fmt.Errorf("not a string")
	}
	return string(t), nil
}

// conditionFromWire is Java Condition.fromWire.
func conditionFromWire(raw json.RawMessage) (Condition, error) {
	t := bytes.TrimSpace(raw)
	var wire map[string]json.RawMessage
	if len(t) == 0 || t[0] != '{' || json.Unmarshal(t, &wire) != nil {
		return Condition{}, fail("a condition must be an object {path, op, value}, got: %s", shortJSON(t))
	}
	path, shown := "", "null"
	if p, ok := wire["path"]; ok && !isNull(p) {
		path = asText(p)
		shown = path
	}
	opRaw, ok := wire["op"]
	if !ok || isNull(opRaw) {
		return Condition{}, fail("'%s' has no operator; use exact, prefix or exists.", shown)
	}
	opText := asText(opRaw)
	var op Op
	switch strings.ToLower(opText) {
	case "exact":
		op = Exact
	case "prefix":
		op = Prefix
	case "exists":
		op = Exists
	case "absent":
		op = Absent
	default:
		return Condition{}, fail("'%s' is not an operator; use exact, prefix or exists.", opText)
	}
	value, hasValue := wire["value"]
	if op == Exists || op == Absent {
		if !hasValue || isNull(value) {
			return NewCondition(path, op, "")
		}
		var b bool
		if json.Unmarshal(value, &b) != nil {
			return Condition{}, fail("'%s' asks exists with value %s; exists takes true or false.", path, shortJSON(value))
		}
		if b == (op == Exists) {
			return NewCondition(path, Exists, "")
		}
		return NewCondition(path, Absent, "")
	}
	if !hasValue || isNull(value) {
		if err := (Condition{Path: path, Op: op}).checkPath(); err != nil {
			return Condition{}, err
		}
		return Condition{}, fail("'%s' asks %s and gives no value.", path, op.Wire())
	}
	v := bytes.TrimSpace(value)
	if v[0] != '"' {
		return Condition{}, fail("'%s' compares with %s; values are strings, so quote it: \"%s\".", path, shortJSON(v), asText(v))
	}
	var s string
	_ = json.Unmarshal(v, &s)
	return NewCondition(path, op, s)
}

func (c Condition) checkPath() error { _, err := Segments(c.Path); return err }

func isNull(raw json.RawMessage) bool { return string(bytes.TrimSpace(raw)) == "null" }

// asText is Jackson's JsonNode.asText: a string's text, another scalar's
// literal, "" for a container.
func asText(raw json.RawMessage) string {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 {
		return ""
	}
	switch t[0] {
	case '"':
		var s string
		_ = json.Unmarshal(t, &s)
		return s
	case '{', '[':
		return ""
	}
	return string(t)
}

// shortJSON is raw JSON for a message, cut short.
func shortJSON(raw []byte) string {
	var b bytes.Buffer
	if json.Compact(&b, raw) != nil {
		b.Reset()
		b.Write(raw)
	}
	s := b.String()
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}
