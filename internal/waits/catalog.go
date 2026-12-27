package waits

import (
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
)

// What the wait APIs check a selection against before they accept it (Java
// EventPayloadCatalog, LiveEventFields, UnfollowedBranches): an event the
// platform publishes, paths its payload carries, and a branch the delivery
// ledger follows.

// CatalogResource names the catalogue in refusals.
const CatalogResource = "event-fields.json"

//go:embed event-fields.json
var catalogJSON []byte

var envelopeFields = []string{"eventId", "occurredAt"}

// field is a catalogued payload field: a scalar (all nil), an object
// (fields set) or a list (element set).
type field struct {
	fields  map[string]*field
	element *field
	// retired are an event's fields that no wait may name any more, though its
	// payloads may still carry them, each with the conditions to name instead.
	retired map[string][]string
}

func (f *field) scalar() bool { return f.fields == nil && f.element == nil }

// Catalog is the shipped catalogue of event payloads.
type Catalog struct {
	events map[string]*field
	// unsent are the events that are sent no more, each with what to do instead.
	unsent map[string]string
	// unsentValues are, by event and field, the values that are sent no more.
	unsentValues map[string]map[string]unsentValues
}

type unsentValues struct {
	Values  []string `json:"values"`
	Instead string   `json:"instead"`
}

var shipped = mustCatalog(catalogJSON)

// ShippedCatalog is the catalogue built into the service.
func ShippedCatalog() *Catalog { return shipped }

func mustCatalog(raw []byte) *Catalog {
	c, err := ParseCatalog(raw)
	if err != nil {
		panic(err)
	}
	return c
}

// ParseCatalog reads a catalogue; keys that start with '_' are comments.
func ParseCatalog(raw []byte) (*Catalog, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, err
	}
	var listed map[string]json.RawMessage
	if err := json.Unmarshal(root["events"], &listed); err != nil || listed == nil {
		return nil, fmt.Errorf(`%s has no "events" object`, CatalogResource)
	}
	c := &Catalog{events: map[string]*field{}}
	for name, v := range listed {
		if strings.HasPrefix(name, "_") {
			continue
		}
		f, err := catalogObject(name, v)
		if err != nil {
			return nil, err
		}
		c.events[name] = f
	}
	if raw := root["unsent"]; raw != nil {
		if err := json.Unmarshal(raw, &c.unsent); err != nil {
			return nil, fmt.Errorf("%s: unsent: %w", CatalogResource, err)
		}
	}
	if raw := root["unsentValues"]; raw != nil {
		if err := json.Unmarshal(raw, &c.unsentValues); err != nil {
			return nil, fmt.Errorf("%s: unsentValues: %w", CatalogResource, err)
		}
	}
	for event, fields := range c.unsentValues {
		for name, v := range fields {
			if payload := c.events[event]; payload == nil || payload.fields[name] == nil || len(v.Values) == 0 || v.Instead == "" {
				return nil, fmt.Errorf("%s: unsentValues: %s.%s is no field of an event, or has no values or nothing instead", CatalogResource, event, name)
			}
		}
	}
	return c, c.readRetired(root["retired"])
}

// unsentValue is why the condition asks for a value that is sent no more; "" when it does not.
func (c *Catalog) unsentValue(event string, cond selection.Condition) string {
	v := c.unsentValues[event][cond.Path]
	if cond.Op != selection.Exact || !slices.Contains(v.Values, cond.Value) {
		return ""
	}
	return event + " is not sent with " + cond.Path + "=" + cond.Value + " any more. " + v.Instead
}

func (c *Catalog) readRetired(raw json.RawMessage) error {
	if raw == nil {
		return nil
	}
	var listed map[string]map[string][]string
	if err := json.Unmarshal(raw, &listed); err != nil {
		return fmt.Errorf("%s: retired: %w", CatalogResource, err)
	}
	for event, fields := range listed {
		payload, ok := c.events[event]
		if !ok {
			return fmt.Errorf("%s: retired names no event: %s", CatalogResource, event)
		}
		for name, instead := range fields {
			if payload.fields[name] != nil || len(instead) == 0 {
				return fmt.Errorf("%s: %s.%s is retired and a field, or has nothing instead", CatalogResource, event, name)
			}
			for _, example := range instead {
				if path, _, ok := strings.Cut(example, "="); !ok || payload.fields[path] == nil {
					return fmt.Errorf("%s: %s.%s: no condition on a field: %s", CatalogResource, event, name, example)
				}
			}
		}
		payload.retired = fields
	}
	return nil
}

func catalogObject(where string, raw json.RawMessage) (*field, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil, fmt.Errorf("%s: %s is not an object of fields", CatalogResource, where)
	}
	out := &field{fields: map[string]*field{}}
	for k, v := range m {
		if strings.HasPrefix(k, "_") {
			continue
		}
		f, err := catalogField(where+"."+k, v)
		if err != nil {
			return nil, err
		}
		out.fields[k] = f
	}
	return out, nil
}

func catalogField(where string, raw json.RawMessage) (*field, error) {
	var s string
	if json.Unmarshal(raw, &s) == nil && s == "scalar" {
		return &field{}, nil
	}
	var list []json.RawMessage
	if json.Unmarshal(raw, &list) == nil && len(list) == 1 {
		e, err := catalogField(where+"[]", list[0])
		if err != nil {
			return nil, err
		}
		if e.element != nil {
			return nil, fmt.Errorf("%s: %s is a list of lists", CatalogResource, where)
		}
		return &field{element: e}, nil
	}
	if f, err := catalogObject(where, raw); err == nil {
		return f, nil
	}
	return nil, fmt.Errorf(`%s: %s is neither "scalar", {…}, ["scalar"] nor [{…}]`, CatalogResource, where)
}

// Events are the catalogued event names, sorted.
func (c *Catalog) Events() []string {
	out := make([]string, 0, len(c.events))
	for n := range c.events {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Knows tells whether the event is catalogued.
func (c *Catalog) Knows(event string) bool { _, ok := c.events[event]; return ok }

// Refusal is why the selection can never match; "" when it can.
func (c *Catalog) Refusal(s selection.Selection) string {
	payload, ok := c.events[s.Event]
	if !ok {
		return c.unknownEvent(s.Event)
	}
	for _, g := range s.When {
		for _, cond := range g {
			if r := cmp.Or(c.unsentValue(s.Event, cond), refusalIn(s.Event, payload, cond)); r != "" {
				return r
			}
		}
	}
	return ""
}

// ConditionRefusal is why one condition can never match on the event.
func (c *Catalog) ConditionRefusal(event string, cond selection.Condition) string {
	payload, ok := c.events[event]
	if !ok {
		return c.unknownEvent(event)
	}
	return cmp.Or(c.unsentValue(event, cond), refusalIn(event, payload, cond))
}

func refusalIn(event string, payload *field, cond selection.Condition) string {
	at := payload
	walked := ""
	for _, seg := range strings.Split(cond.Path, ".") {
		each := strings.HasSuffix(seg, "[]")
		name := strings.TrimSuffix(seg, "[]")
		here := walked
		if at.scalar() {
			return event + "'s '" + here + "' is a single value, so '" + cond.Path + "' never resolves; compare '" +
				here + "' itself."
		}
		if at.element != nil {
			return event + "'s '" + here + "' is a list, so '" + cond.Path + "' never resolves; write '" + here +
				"[]." + name + "' to look into its elements."
		}
		f := at.fields[name]
		path := name
		if here != "" {
			path = here + "." + name
		}
		if f == nil {
			if instead, ok := at.retired[name]; ok {
				return event + "'s '" + name + "' is an internal id that goes away, so a wait may not name it any more. " + nameInstead(instead)
			}
			return unknownField(event, here, name, path, at)
		}
		if each && f.element == nil {
			return event + "'s '" + path + "' is not a list; drop the [] from '" + cond.Path + "'."
		}
		if each {
			at, walked = f.element, path+"[]"
		} else {
			at, walked = f, path
		}
	}
	if cond.Op == selection.Exact || cond.Op == selection.Prefix {
		if at.element != nil {
			into := "'" + walked + "[]'"
			if at.element.fields != nil {
				into = "'" + walked + "[].<field>' (" + names(at.element) + ")"
			}
			return event + "'s '" + walked + "' is a list, and " + cond.Op.Wire() +
				" never matches a whole list; write " + into + " to compare its elements."
		}
		if at.fields != nil {
			return event + "'s '" + walked + "' is an object, and " + cond.Op.Wire() +
				" never matches a whole object; compare one of its fields: " + names(at) + "."
		}
	}
	return ""
}

// retires tells whether the path is of a retired field of the event.
func (c *Catalog) retires(event, path string) bool {
	payload := c.events[event]
	if payload == nil {
		return false
	}
	first, _, _ := strings.Cut(path, ".")
	return payload.retired[strings.TrimSuffix(first, "[]")] != nil
}

func (c *Catalog) unknownEvent(event string) string {
	if instead, ok := c.unsent[event]; ok {
		return "'" + event + "' is not sent any more. " + instead
	}
	hint := "."
	if javaLen(event) >= 3 {
		if name, ok := closest(event, c.Events()); ok {
			hint = "; did you mean '" + name + "'?"
		}
	}
	return "'" + event + "' is not an event the platform publishes" + hint + " A new event needs an entry in " +
		CatalogResource + " first."
}

func unknownField(event, parent, name, path string, object *field) string {
	var b strings.Builder
	b.WriteString(event + " carries no field '" + path + "'")
	if parent == "" && (name == envelopeFields[0] || name == envelopeFields[1]) {
		b.WriteString(" (" + name + " rides the envelope, not the payload)")
	}
	keys := make([]string, 0, len(object.fields))
	for k := range object.fields {
		keys = append(keys, k)
	}
	for k := range object.retired {
		keys = append(keys, k)
	}
	hint, ok := closest(name, keys)
	if instead, retired := object.retired[hint]; ok && retired {
		b.WriteString(". " + nameInstead(instead))
	} else if ok {
		if parent != "" {
			hint = parent + "." + hint
		}
		b.WriteString("; did you mean '" + hint + "'?")
	} else {
		b.WriteByte('.')
	}
	if parent == "" {
		b.WriteString(" Its fields: ")
	} else {
		b.WriteString(" The fields of '" + parent + "': ")
	}
	b.WriteString(names(object) + ".")
	return b.String()
}

// nameInstead says which fields to name in the place of a retired one, by
// example: "Name 'repository' and 'projectSlug' instead, for example …".
func nameInstead(examples []string) string {
	fields := make([]string, len(examples))
	for i, e := range examples {
		path, _, _ := strings.Cut(e, "=")
		fields[i] = "'" + path + "'"
	}
	return "Name " + strings.Join(fields, " and ") + " instead, for example " + strings.Join(examples, " ") + "."
}

func names(object *field) string {
	keys := make([]string, 0, len(object.fields))
	for k := range object.fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for i, k := range keys {
		if object.fields[k].element != nil {
			keys[i] = k + "[]"
		}
	}
	return strings.Join(keys, ", ")
}

// closest is the best did-you-mean for typed among candidates.
func closest(typed string, candidates []string) (string, bool) {
	t := strings.ToLower(typed)
	best, bestRank, bestDist, found := "", 0, 0, false
	for _, cand := range candidates {
		c := strings.ToLower(cand)
		d := levenshtein(t, c)
		var rank int
		switch {
		case c == t:
			rank = 0
		case d <= 3 && d < javaLen(t):
			rank = 1
		case strings.Contains(c, t) || strings.Contains(t, c):
			rank = 2
		case abbreviates(t, c):
			rank = 3
		default:
			continue
		}
		if !found || rank < bestRank || (rank == bestRank && (d < bestDist || (d == bestDist && cand < best))) {
			best, bestRank, bestDist, found = cand, rank, d, true
		}
	}
	return best, found
}

func abbreviates(a, b string) bool {
	ar, br := []rune(a), []rune(b)
	shorter, longer := ar, br
	if len(ar) > len(br) {
		shorter, longer = br, ar
	}
	if len(shorter) < 4 || shorter[0] != longer[0] {
		return false
	}
	at := 0
	for i := 0; i < len(longer) && at < len(shorter); i++ {
		if longer[i] == shorter[at] {
			at++
		}
	}
	return at == len(shorter)
}

func levenshtein(a, b string) int {
	ar, br := []rune(a), []rune(b)
	prev := make([]int, len(br)+1)
	cur := make([]int, len(br)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ar); i++ {
		cur[0] = i
		for j := 1; j <= len(br); j++ {
			sub := prev[j-1]
			if ar[i-1] != br[j-1] {
				sub++
			}
			cur[j] = min(sub, min(prev[j], cur[j-1])+1)
		}
		prev, cur = cur, prev
	}
	return prev[len(br)]
}

// --- the live stream as second witness (qits-3226) ----------------------------------------

// witnessWindows are read back in turn, each capped at the configured one.
var witnessWindows = []time.Duration{time.Hour, 24 * time.Hour, 7 * 24 * time.Hour}

// FieldRefusal is Java LiveEventFields.refusal: the catalogue's refusal,
// unless recent events of the name carry every condition it refuses (and, for
// an uncatalogued event, one was published). A nil log or a zero window is
// the catalogue alone. A retired field, and an event or a value that is sent no more, is refused
// whatever recent events carry.
func FieldRefusal(ctx context.Context, c *Catalog, log RecentEvents, window time.Duration, s selection.Selection,
	now time.Time, logger *slog.Logger) string {
	refused := c.Refusal(s)
	if _, gone := c.unsent[s.Event]; gone || refused == "" || log == nil || window <= 0 {
		return refused
	}
	if logger == nil {
		logger = slog.Default()
	}
	uncatalogued := !c.Knows(s.Event)
	type open struct {
		cond   selection.Condition
		reason string
	}
	var pending []open
	seen := map[selection.Condition]bool{}
	for _, g := range s.When {
		for _, cond := range g {
			if r := c.ConditionRefusal(s.Event, cond); r != "" && !seen[cond] {
				if c.retires(s.Event, cond.Path) || c.unsentValue(s.Event, cond) != "" {
					return r
				}
				seen[cond] = true
				pending = append(pending, open{cond, r})
			}
		}
	}
	witnesses := map[string]string{}
	published := !uncatalogued
	publishedBy := ""
	for _, w := range windowsUpTo(window) {
		frames, err := log.Since(ctx, s.Event, now.Add(-w))
		if err != nil {
			logger.Debug("wait check: recent events not read, so the catalogue's answer stands", "event", s.Event, "error", err)
			return refused
		}
		for _, f := range frames {
			payload, ok := selection.ParsePayload(f.Payload).(map[string]any)
			if !ok {
				continue
			}
			if !published {
				published, publishedBy = true, f.ID
			}
			kept := pending[:0]
			for _, p := range pending {
				if resolves(payload, strings.Split(p.cond.Path, "."), p.cond.Op) {
					witnesses[p.cond.Path] = f.ID
					continue
				}
				kept = append(kept, p)
			}
			pending = kept
		}
		if published && len(pending) == 0 {
			if uncatalogued {
				logger.Warn("wait check: an event not in "+CatalogResource+" was published; admitted on live evidence,"+
					" so the catalogue lacks its entry", "event", s.Event, "witness", publishedBy)
			}
			for path, id := range witnesses {
				logger.Warn("wait check: a field not in "+CatalogResource+" is carried by a recent event; admitted on"+
					" live evidence, so the catalogue lacks the field", "event", s.Event, "path", path, "witness", id)
			}
			return ""
		}
	}
	if uncatalogued || len(pending) == 0 {
		return refused
	}
	return pending[0].reason
}

func windowsUpTo(limit time.Duration) []time.Duration {
	var out []time.Duration
	for _, w := range witnessWindows {
		if w < limit {
			out = append(out, w)
		}
	}
	return append(out, limit)
}

// resolves tells whether node carries the path as the evaluator walks it.
func resolves(node any, segs []string, op selection.Op) bool {
	if len(segs) == 0 {
		if op != selection.Exact && op != selection.Prefix {
			return true
		}
		switch node.(type) {
		case map[string]any, []any:
			return false
		}
		return true
	}
	obj, ok := node.(map[string]any)
	if !ok {
		return false
	}
	seg := segs[0]
	each := strings.HasSuffix(seg, "[]")
	child := obj[strings.TrimSuffix(seg, "[]")]
	if child == nil {
		return false
	}
	if !each {
		return resolves(child, segs[1:], op)
	}
	list, ok := child.([]any)
	if !ok {
		return false
	}
	for _, e := range list {
		if resolves(e, segs[1:], op) {
			return true
		}
	}
	return false
}

// --- branches the ledger never follows (qits-1960) ----------------------------------------

var releasedTag = regexp.MustCompile(`^\d{4}\.\d{3,4}\.\d{1,6}$`)

// UnfollowedRefusal is why a wait can never be announced because it names a
// branch nothing follows, or a step's state that is not sent (stepRefusal); ""
// for every other event, path and branch.
//
// BranchDeliveryChanged follows only a request's named branches, never main,
// release/*, maintenance/* or a tag. ReleaseRequestStateChanged never carries a
// maintenance/ branch either: a machine bump is committed onto the fold of the
// consumer's release request, so its branches[] hold only main and ticket or
// epic branches (qits-5250).
func UnfollowedRefusal(s selection.Selection) string {
	switch s.Event {
	case BranchDeliveryChanged:
		return unfollowedDeliveryBranch(s)
	case ReleaseRequestStateChanged:
		return maintenanceBranchOnRequest(s)
	case ReleaseRequestStepChanged:
		return stepRefusal(s)
	}
	return ""
}

func unfollowedDeliveryBranch(s selection.Selection) string {
	for _, g := range s.When {
		for _, c := range g {
			if c.Path != "branch" {
				continue
			}
			v := c.Value
			exact := c.Op == selection.Exact && (strings.HasPrefix(v, "release/") || strings.HasPrefix(v, "maintenance/") ||
				v == "main" || strings.HasPrefix(v, "refs/tags/") || releasedTag.MatchString(v))
			prefix := c.Op == selection.Prefix && (strings.HasPrefix(v, "release/") || strings.HasPrefix(v, "maintenance/"))
			if exact || prefix {
				return "BranchDeliveryChanged is never announced for '" + v + "': the delivery ledger follows only a" +
					" request's named branches, never main, release/*, maintenance/* or a tag. To follow a machine bump," +
					" wait on the repository's release requests: --event ReleaseRequestStateChanged --when" +
					" 'repoName=<repository> projectSlug=<project> state=FINALIZED' --when 'repoName=<repository> projectSlug=<project>" +
					" state=REJECTED', then check the" +
					" request carries the change with qits release-request dependencies."
			}
		}
	}
	return ""
}

func maintenanceBranchOnRequest(s selection.Selection) string {
	for _, g := range s.When {
		for _, c := range g {
			if c.Path != "branches[]" {
				continue
			}
			v := c.Value
			exact := c.Op == selection.Exact && strings.HasPrefix(v, "maintenance/")
			prefix := c.Op == selection.Prefix && (strings.HasPrefix(v, "maintenance/") || v == "maintenance")
			if exact || prefix {
				return "No release request names a '" + v + "' branch: a machine bump is committed onto the fold of the" +
					" repository's release request, whose sources are main and the ticket or epic branches that joined it." +
					" Wait on --when 'repoName=<repository> projectSlug=<project> state=FINALIZED' --when" +
					" 'repoName=<repository> projectSlug=<project> state=REJECTED'" +
					" instead, then check the request carries the change with qits release-request dependencies."
			}
		}
	}
	return ""
}
