package workids

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
)

const item = "01a250f3-0000-7000-8000-0000000000aa"

// A qualified id is looked up once: it never stands for another item. A failure is not kept.
func TestWhatAQualifiedIDStandsForIsKept(t *testing.T) {
	asked, answer := 0, errors.New("connection refused")
	ids := IDs{Lookup: func(_ context.Context, ref string) (Ref, bool, error) {
		asked++
		switch ref {
		case "qits-3":
			return Ref{}, true, answer
		case "qits-4":
			return Ref{QualifiedID: "qits-4"}, true, answer
		}
		return Ref{WorkID: strings.ToUpper(item)}, ref == "qits-1", answer
	}}
	find := func(ref, want string, found, fails bool, lookups int) {
		t.Helper()
		if id, ok, err := ids.Find(t.Context(), ref); id.WorkID != want || ok != found || (err != nil) != fails || asked != lookups {
			t.Errorf("%q: %+v %v %v after %d lookups", ref, id, ok, err, asked)
		}
	}
	find(strings.ToUpper(item), item, true, false, 0)
	find("  ", "", false, false, 0)
	find("qits-1", "", false, true, 1)
	answer = nil
	find(" qits-1 ", item, true, false, 2)
	find("qits-1", item, true, false, 2)
	find("qits-2", "", false, false, 3)
	find("qits-2", "", false, false, 4)
	find("qits-3", "", false, true, 5) // an answer without its ids is not "no such item"
	find("qits-4", "", true, false, 6)
	find("qits-4", "", true, false, 6)
	if _, _, err := (&IDs{}).Find(t.Context(), "qits-1"); err == nil {
		t.Error("an id nobody can look up is no error")
	}
}

func TestWhatNamesAnItem(t *testing.T) {
	for _, c := range []struct {
		id, qualified string
		want          Ref
	}{
		{strings.ToUpper(item), " QITS-1 ", Ref{"qits-1", item}}, {"Qits-1", "", Ref{"qits-1", ""}}, {"", "qits-1", Ref{"qits-1", ""}},
		{"my-app-12", "", Ref{"my-app-12", ""}}, {item, item, Ref{"", item}}, {"qits-0", "", Ref{"", "qits-0"}}, {"w1", "", Ref{"", "w1"}},
		{"01a250f3-0000-7000-8000-100000000001", "", Ref{"", "01a250f3-0000-7000-8000-100000000001"}}, {" ", "", Ref{}},
	} {
		if got := RefOf(c.id, c.qualified); got != c.want {
			t.Errorf("%q %q: %+v, want %+v", c.id, c.qualified, got, c.want)
		}
	}
	one := Ref{"qits-1", item}
	for _, c := range []struct {
		of   Ref
		want bool
	}{{Ref{"qits-1", ""}, true}, {Ref{"", item}, true}, {Ref{"qits-2", item}, false}, {Ref{"other-1", ""}, false}, {Ref{}, false}} {
		if one.Is(c.of) != c.want || c.of.Is(one) != c.want {
			t.Errorf("%+v is %+v: not %v", one, c.of, c.want)
		}
	}
	if (Ref{}).Is(Ref{}) {
		t.Error("nothing is something")
	}
}

// The UUID of an item is asked for only while a row lacks its qualified id, and a failure is one.
func TestAnItemsUUIDIsAskedForOnlyWhenARowNeedsIt(t *testing.T) {
	asked, missing := 0, false
	var away error
	ids := IDs{Missing: func(context.Context) (bool, error) { return missing, nil },
		Lookup: func(_ context.Context, ref string) (Ref, bool, error) {
			asked++
			return Ref{WorkID: item}, ref == "qits-1", away
		}}
	refs := func(want []Ref, lookups int, in ...Ref) {
		t.Helper()
		got, err := ids.Refs(t.Context(), in)
		if err != nil || !slices.Equal(got, want) || asked != lookups {
			t.Errorf("%+v: %+v %v after %d lookups, want %+v after %d", in, got, err, asked, want, lookups)
		}
	}
	refs([]Ref{{"qits-1", ""}}, 0, Ref{"qits-1", ""})
	missing = true
	refs([]Ref{{"qits-9", item}, {"", item}}, 0, Ref{"qits-9", item}, Ref{"", item})
	away = errors.New("connection refused")
	var failed *LookupError
	if _, err := ids.Ref(t.Context(), "qits-1", ""); !errors.As(err, &failed) || failed.Ref != "qits-1" {
		t.Errorf("away: %v", err)
	}
	away, asked = nil, 0
	refs([]Ref{{"qits-1", item}, {"qits-1", item}}, 1, Ref{"qits-1", ""}, Ref{"qits-1", ""})
	refs([]Ref{{"qits-2", ""}, {"qits-1", item}}, 2, Ref{"qits-2", ""}, Ref{"qits-1", ""})
}

// qits-projects says no UUID, and each side of a comparison may have one id alone: rows that have the UUID
// are found by a qualified id, and rows that have the qualified id by a UUID.
func TestTheOtherIDIsFoundWithoutTheUUIDInTheAnswer(t *testing.T) {
	const gone, other = "01a250f3-0000-7000-8000-0000000000bb", "01a250f3-0000-7000-8000-0000000000cc"
	names := map[string]string{item: "qits-1", "qits-1": "qits-1", other: "qits-2", "qits-2": "qits-2", "qits-3": "qits-3"}
	asked, away, unlinked := map[string]int{}, "", true
	var mu sync.Mutex
	newIDs := func() *IDs {
		return &IDs{Lookup: func(_ context.Context, ref string) (Ref, bool, error) {
			mu.Lock()
			defer mu.Unlock()
			asked[ref]++
			if ref == away {
				return Ref{}, false, errors.New("connection refused")
			}
			return Ref{QualifiedID: names[ref]}, names[ref] != "", nil
		},
			Missing:  func(context.Context) (bool, error) { return true, nil },
			Unnamed:  func(context.Context) ([]string, error) { return []string{gone, item, "qits-9"}, nil },
			Unlinked: func(context.Context) (bool, error) { return unlinked, nil },
		}
	}
	ids := newIDs()
	var failed *LookupError
	for _, away = range []string{item, gone} {
		if _, err := newIDs().Ref(t.Context(), "qits-1", ""); !errors.As(err, &failed) || failed.Ref != away {
			t.Errorf("a row's item cannot be asked for: %v", err) // it may be the one
		}
	}
	away = other
	if _, err := ids.Ref(t.Context(), other, ""); !errors.As(err, &failed) {
		t.Errorf("a UUID that cannot be asked for: %v", err)
	}
	away = ""
	clear(asked)
	for range 2 {
		got, err := ids.Refs(t.Context(), []Ref{{"qits-1", ""}, {"qits-3", ""}, {"qits-404", ""}, {"", other}, {"", gone}, {"", "w-1"}})
		want := []Ref{{"qits-1", item}, {"qits-3", ""}, {"qits-404", ""}, {"qits-2", other}, {"", gone}, {"", "w-1"}}
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%+v %v, want %+v", got, err, want)
		}
	}
	if asked[item] != 1 || asked[gone] != 1 || asked[other] != 1 {
		t.Errorf("asked again for what is known: %v", asked)
	}
	unlinked = false
	if got, err := ids.Ref(t.Context(), other, ""); err != nil || got != (Ref{"", other}) {
		t.Errorf("no row needs the qualified id: %+v %v", got, err)
	}
	bad := IDs{Lookup: func(_ context.Context, ref string) (Ref, bool, error) {
		return Ref{QualifiedID: "qits-7", WorkID: item}, true, nil
	}}
	if _, err := bad.Name(t.Context(), other); err == nil {
		t.Error("another item's answer was taken")
	}
	bad.Lookup = func(context.Context, string) (Ref, bool, error) { return Ref{WorkID: item}, true, nil }
	if _, err := bad.Name(t.Context(), item); err == nil {
		t.Error("an item without its qualified id is no error")
	}
}

func TestTheProjectOfAQualifiedID(t *testing.T) {
	for id, want := range map[string]string{"nodes-12": "nodes", " My-App-12 ": "my-app", "app-2-7": "app-2", "nodes": "", "nodes-0": "", item: "", "": ""} {
		if got := ProjectOf(id); got != want {
			t.Errorf("%q: %q, want %q", id, got, want)
		}
	}
}
