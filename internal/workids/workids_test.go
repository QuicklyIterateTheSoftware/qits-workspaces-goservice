package workids

import (
	"context"
	"errors"
	"strings"
	"testing"
)

const item = "01a250f3-0000-7000-8000-0000000000aa"

// A qualified id is looked up once: it never stands for another item. A failure is not kept.
func TestWhatAQualifiedIDStandsForIsKept(t *testing.T) {
	asked, answer := 0, errors.New("connection refused")
	ids := IDs{Lookup: func(_ context.Context, ref string) (string, bool, error) {
		asked++
		if ref == "qits-3" {
			return "qits-3", true, answer
		}
		return strings.ToUpper(item), ref == "qits-1", answer
	}}
	find := func(ref, want string, found, fails bool, lookups int) {
		t.Helper()
		if id, ok, err := ids.Find(t.Context(), ref); id != want || ok != found || (err != nil) != fails || asked != lookups {
			t.Errorf("%q: %q %v %v after %d lookups", ref, id, ok, err, asked)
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
	find("qits-3", "", false, true, 5) // an answer without the UUID is not "no such item"
	if _, _, err := (&IDs{}).Find(t.Context(), "qits-1"); err == nil {
		t.Error("an id nobody can look up is no error")
	}
}
