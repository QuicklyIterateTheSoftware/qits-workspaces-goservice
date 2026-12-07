package selection

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

// Ported from qits-eventstream's EventSelectionTest: the JSON wire form, and
// every check the constructor makes.

func exact(p, v string) Condition  { return Condition{Path: p, Op: Exact, Value: v} }
func prefix(p, v string) Condition { return Condition{Path: p, Op: Prefix, Value: v} }
func exists(p string) Condition    { return Condition{Path: p, Op: Exists} }
func absent(p string) Condition    { return Condition{Path: p, Op: Absent} }

// must is the selection, failing the test on an error: must(t)(New(...)).
func must(t *testing.T) func(Selection, error) Selection {
	return func(s Selection, err error) Selection {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
}

func refused(t *testing.T, err error, fragment string) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("want a refusal with %q, got %v", fragment, err)
	}
	if !strings.Contains(e.Message, fragment) {
		t.Fatalf("%q does not contain %q", e.Message, fragment)
	}
}

func TestTheJSONFormIsTheWireShape(t *testing.T) {
	s := must(t)(New("EntityTransitioned", [][]Condition{
		{exact("entities[].number", "qits-123"), exact("entities[].status", "VERIFIED")},
		{prefix("actor", "agent:"), exists("a"), absent("b")}}))
	want := `{"event":"EntityTransitioned","when":[` +
		`[{"path":"entities[].number","op":"exact","value":"qits-123"},` +
		`{"path":"entities[].status","op":"exact","value":"VERIFIED"}],` +
		`[{"path":"actor","op":"prefix","value":"agent:"},` +
		`{"path":"a","op":"exists","value":true},` +
		`{"path":"b","op":"exists","value":false}]]}`
	if got := s.JSON(); got != want {
		t.Fatalf("%s\nwant\n%s", got, want)
	}
	back, err := Parse([]byte(s.JSON()))
	if err != nil || !reflect.DeepEqual(back, s) {
		t.Fatalf("%+v %v", back, err)
	}
}

func TestTheJSONFormReadsLeniently(t *testing.T) {
	read, err := Parse([]byte(`{"event":"E","when":[[
	  {"path":"a","op":"EXISTS"},
	  {"path":"b","op":"absent"},
	  {"path":"c","op":"exists","value":false},
	  {"path":"d","op":"Exact","value":"x"}]]}`))
	if err != nil {
		t.Fatal(err)
	}
	if want := []Condition{exists("a"), absent("b"), absent("c"), exact("d", "x")}; !reflect.DeepEqual(read.When[0], want) {
		t.Fatalf("%+v", read.When[0])
	}
	for _, raw := range []string{`{"event":"E"}`, `{"event":"E","when":[]}`, `{"event":"E","when":null}`} {
		s, err := Parse([]byte(raw))
		if err != nil || s.Event != "E" || !s.Unconditional() {
			t.Fatalf("%s: %+v %v", raw, s, err)
		}
	}
}

func TestInvalidJSONIsRefusedWithOurMessage(t *testing.T) {
	for raw, fragment := range map[string]string{
		`{"event":"E","when":[[{"path":"a","op":"regex","value":"x"}]]}`:   "not an operator",
		`{"event":"E","when":[[{"path":"a","op":"exact","value":3}]]}`:     "values are strings",
		`{"event":"E","when":[[{"path":"a","op":"exists","value":"no"}]]}`: "true or false",
		`{"event":"E","when":[[{"path":"a","op":"exact"}]]}`:               "gives no value",
		`{"event":"E","when":[[]]}`:                                        "is empty",
		`{"when":[]}`:                                                      "names no event",
		`{"event":"E","when":[[{"path":"","op":"exists"}]]}`:               "empty path",
		`{"event":`:                     "not valid JSON",
		`null`:                          "is empty",
		``:                              "not valid JSON",
		`{"event":"E","when":[[null]]}`: "has an empty condition",
		`{"event":"E","when":[[{"op":"exists"}]]}`: "empty path",
		`{"event":"E","when":[[{"path":"a"}]]}`:    "'a' has no operator",
		`{"event":"E","when":[[{"value":"x"}]]}`:   "'null' has no operator",
		`{"event":"E","when":[["a"]]}`:             "must be an object",
		`{"event":"E","other":1}`:                  "not valid JSON",
	} {
		_, err := Parse([]byte(raw))
		refused(t, err, fragment)
	}
}

func TestTheValueMessagesNameTheValue(t *testing.T) {
	_, err := Parse([]byte(`{"event":"E","when":[[{"path":"a","op":"exact","value":3}]]}`))
	refused(t, err, `'a' compares with 3; values are strings, so quote it: "3".`)
	_, err = Parse([]byte(`{"event":"E","when":[[{"path":"a","op":"exists","value":"no"}]]}`))
	refused(t, err, `'a' asks exists with value "no"; exists takes true or false.`)
}

func TestTheEventIsOneExactName(t *testing.T) {
	for _, bad := range []string{"*", " ", "", "Build Status", strings.Repeat("x", 129), "1abc"} {
		if _, err := New(bad, nil); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	if s, err := New("SCMRelease", nil); err != nil || s.Event != "SCMRelease" {
		t.Fatal(s, err)
	}
	if _, err := New(strings.Repeat("x", 128), nil); err != nil {
		t.Fatal(err)
	}
}

func TestTheCapsHold(t *testing.T) {
	groups := func(n int) [][]Condition {
		out := make([][]Condition, n)
		for i := range out {
			out[i] = []Condition{exists("a")}
		}
		return out
	}
	_, err := New("E", groups(17))
	refused(t, err, "17 groups; the most is 16")
	if s, err := New("E", groups(16)); err != nil || len(s.When) != 16 {
		t.Fatal(err)
	}
	nine := make([]Condition, 9)
	for i := range nine {
		nine[i] = exists("a")
	}
	_, err = New("E", [][]Condition{nine})
	refused(t, err, "9 conditions")
	_, err = NewCondition("a.b.c.d.e.f.g.h.i", Exists, "")
	refused(t, err, "9 segments")
	if _, err := NewCondition("a.b.c.d.e.f.g.h", Exists, ""); err != nil {
		t.Fatal(err)
	}
	_, err = NewCondition(strings.Repeat("a", 257), Exists, "")
	refused(t, err, "longer than 256")
	_, err = NewCondition("a", Exact, strings.Repeat("v", 1025))
	refused(t, err, "longer than 1024")
}

// The same caps hold on the wire, so an untrusted selection stays small.
func TestTheCapsHoldOnTheWire(t *testing.T) {
	group := `[{"path":"a","op":"exists"}]`
	_, err := Parse([]byte(`{"event":"E","when":[` + strings.Repeat(group+",", 16) + group + `]}`))
	refused(t, err, "17 groups")
	cond := `{"path":"a","op":"exists"}`
	_, err = Parse([]byte(`{"event":"E","when":[[` + strings.Repeat(cond+",", 8) + cond + `]]}`))
	refused(t, err, "9 conditions")
	_, err = Parse([]byte(`{"event":"E","when":[[{"path":"` + strings.Repeat("a", 257) + `","op":"exists"}]]}`))
	refused(t, err, "longer than 256")
	_, err = Parse([]byte(`{"event":"E","when":[[{"path":"a","op":"exact","value":"` + strings.Repeat("v", 1025) + `"}]]}`))
	refused(t, err, "longer than 1024")
	_, err = Parse([]byte(`{"event":"` + strings.Repeat("x", 129) + `"}`))
	refused(t, err, "is not an event name")
	_, err = Parse([]byte(`{"event":"E","pad":"` + strings.Repeat("x", MaxJSON) + `"}`))
	refused(t, err, "longer than")
}

func TestConditionsCheckTheirValues(t *testing.T) {
	_, err := NewCondition("a", Prefix, "")
	refused(t, err, "use exists")
	_, err = NewCondition("a", Exists, "x")
	refused(t, err, "takes none")
	_, err = NewCondition("a", 0, "x")
	refused(t, err, "no operator")
	if c, err := NewCondition("a", Exact, ""); err != nil || c.Value != "" {
		t.Fatal(err)
	}
}

func TestTheSelectionIsACopy(t *testing.T) {
	group := []Condition{exists("a")}
	when := [][]Condition{group}
	s := must(t)(New("E", when))
	group[0] = exists("b")
	when[0] = []Condition{exists("c")}
	if !reflect.DeepEqual(s.When, [][]Condition{{exists("a")}}) {
		t.Fatalf("%+v", s.When)
	}
}
