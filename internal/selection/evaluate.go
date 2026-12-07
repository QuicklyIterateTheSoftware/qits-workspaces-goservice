package selection

import (
	"bytes"
	"encoding/json"
	"strings"
)

// MaxPayload bounds the payload ParsePayload reads. A larger one is no tree:
// only an absent path holds over it.
const MaxPayload = 4 << 20

// ParsePayload is a payload as a tree (objects map[string]any, numbers
// json.Number), or nil when it is blank, not JSON or over MaxPayload. Nil is a
// payload with no paths.
func ParsePayload(payload string) any {
	if strings.TrimSpace(payload) == "" || len(payload) > MaxPayload {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(payload))
	dec.UseNumber()
	var v any
	// As Jackson's readTree: the first value, whatever follows it.
	if err := dec.Decode(&v); err != nil {
		return nil
	}
	return v
}

// Matches tells whether an event of name with this payload tree matches.
func Matches(s Selection, name string, payload any) bool {
	return s.Event == name && MatchesPayload(s, payload)
}

// MatchesPayload is the when alone, without the name.
//
// The rules (Java EventSelectionEvaluator): a plain segment reads an object
// field; a segment that reaches an array, a scalar or nothing makes the path
// absent; JSON null is absent; values compare as strings (a string by its
// text, anything else by its JSON literal). A segment name[] holds when some
// element of the array satisfies the rest, and every condition of a group
// through the same name[] is checked against the same element.
func MatchesPayload(s Selection, payload any) bool {
	if s.Unconditional() {
		return true
	}
	for _, g := range s.When {
		if GroupMatches(g, payload) {
			return true
		}
	}
	return false
}

// GroupMatches tells whether every condition of one group holds.
func GroupMatches(group []Condition, payload any) bool {
	pending := make([]pendingCondition, 0, len(group))
	for _, c := range group {
		segs, err := Segments(c.Path)
		if err != nil {
			return false
		}
		pending = append(pending, pendingCondition{segs, c})
	}
	return allHold(pending, payload)
}

type pendingCondition struct {
	segments  []string
	condition Condition
}

func allHold(conds []pendingCondition, node any) bool {
	var order []string
	buckets := map[string][]pendingCondition{}
	heads := map[string][]string{}
	for _, p := range conds {
		at := firstArraySegment(p.segments)
		if at < 0 {
			if !holds(p.condition, walk(node, p.segments)) {
				return false
			}
			continue
		}
		head := p.segments[:at+1]
		key := strings.Join(head, ".")
		if _, ok := buckets[key]; !ok {
			order = append(order, key)
			heads[key] = head
		}
		buckets[key] = append(buckets[key], pendingCondition{p.segments[at+1:], p.condition})
	}
	for _, key := range order {
		if !someElementHolds(node, heads[key], buckets[key]) {
			return false
		}
	}
	return true
}

func someElementHolds(node any, head []string, rest []pendingCondition) bool {
	names := make([]string, len(head))
	for i, s := range head {
		names[i] = strings.TrimSuffix(s, "[]")
	}
	array, ok := walk(node, names).([]any)
	if !ok {
		return false
	}
	for _, e := range array {
		if allHold(rest, e) {
			return true
		}
	}
	return false
}

func firstArraySegment(segs []string) int {
	for i, s := range segs {
		if strings.HasSuffix(s, "[]") {
			return i
		}
	}
	return -1
}

// walk follows object fields. Anything that is not an object on the way, or
// JSON null at the end, is absent (nil).
func walk(node any, fields []string) any {
	cur := node
	for _, f := range fields {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = obj[f]
	}
	return cur
}

func holds(c Condition, at any) bool {
	switch c.Op {
	case Exists:
		return at != nil
	case Absent:
		return at == nil
	case Exact:
		return at != nil && AsString(at) == c.Value
	case Prefix:
		return at != nil && strings.HasPrefix(AsString(at), c.Value)
	}
	return false
}

// AsString is a JSON value as the evaluator compares it: a string is its
// text; anything else its compact JSON literal.
func AsString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	if n, ok := v.(json.Number); ok {
		return n.String()
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if enc.Encode(v) != nil {
		return ""
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// MatchedGroup is the index of the first group the payload satisfies, or -1
// when none does (an unconditional selection, or a payload that no longer
// fits).
func MatchedGroup(s Selection, payload any) int {
	for i, g := range s.When {
		if GroupMatches(g, payload) {
			return i
		}
	}
	return -1
}
