package selection

import (
	"reflect"
	"strings"
	"testing"
)

// Ported from qits-eventstream's EventSelectionGrammarTest: what each token
// reads as, what it refuses, and that format reads back.

func TestTheFourForms(t *testing.T) {
	got, err := ParseGroup("entities[].status=VERIFIED version^=2026. releaseRequestId? !previousStatus")
	want := []Condition{exact("entities[].status", "VERIFIED"), prefix("version", "2026."), exists("releaseRequestId"), absent("previousStatus")}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestQuotedValuesHoldSpacesQuotesAndNothing(t *testing.T) {
	got, err := ParseGroup("title=\"two words\"   note=\"\"\tq=\"say \\\"hi\\\" \\\\ ok\"")
	want := []Condition{exact("title", "two words"), exact("note", ""), exact("q", `say "hi" \ ok`)}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestAValueMayContainOperatorCharactersAfterTheOperator(t *testing.T) {
	got, err := ParseGroup("ref=a=b^c?!")
	if err != nil || !reflect.DeepEqual(got, []Condition{exact("ref", "a=b^c?!")}) {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestFormatReadsBackToTheSameConditions(t *testing.T) {
	group := []Condition{exact("entities[].number", "qits-123"), exact("title", "two words"), exact("note", ""),
		exact("q", `say "hi" \ ok`), prefix("v", "2026."), exists("a.b"), absent("c")}
	got, err := ParseGroup(Format(group))
	if err != nil || !reflect.DeepEqual(got, group) {
		t.Fatalf("%q: %+v %v", Format(group), got, err)
	}
}

func TestParseBuildsTheWholeSelection(t *testing.T) {
	s, err := ParseText("BuildStatusChanged", []string{"runId=r1 status=SUCCEEDED", "runId=r1 status=FAILED"})
	if err != nil || s.Event != "BuildStatusChanged" || len(s.When) != 2 {
		t.Fatalf("%+v %v", s, err)
	}
	if got := Describe(s); got != "BuildStatusChanged when (runId=r1 status=SUCCEEDED) or (runId=r1 status=FAILED)" {
		t.Fatal(got)
	}
	if got := Describe(must(t)(ParseText("BuildStatusChanged", nil))); got != "BuildStatusChanged" {
		t.Fatal(got)
	}
	if got := Describe(must(t)(ParseText("E", []string{"a=1"}))); got != "E when a=1" {
		t.Fatal(got)
	}
}

func TestMalformedGroupsAreRefusedWithAReason(t *testing.T) {
	for _, g := range []string{"", "   ", "status", "=VERIFIED", "status==VERIFIED", "status=", "status~x",
		"status?x", "!", "!status=x", "status=\"open", "status=ab\"c", "status=\"a\"b", "status^=",
		"status^=\"\"", "entities[status=x", "entities[0].status=x", "a..b=x", ".a=x", "a.=x", "1a=x",
		"a b c d e f g h i"} {
		_, err := ParseGroup(g)
		if err == nil || len(err.Error()) <= 10 {
			t.Errorf("%q: %v", g, err)
		}
	}
}

func TestTheMessageNamesTheToken(t *testing.T) {
	_, err := ParseGroup("ok=1 status~x")
	if err == nil || !strings.HasPrefix(err.Error(), "'status~x'") {
		t.Fatal(err)
	}
}

func TestAnInvalidPathIsReportedWithTheToken(t *testing.T) {
	_, err := ParseGroup("a[0]=x")
	if err == nil || !strings.Contains(err.Error(), "'a[0]=x'") || !strings.Contains(err.Error(), "entities[].status") {
		t.Fatal(err)
	}
}

func TestTooManyConditionsInOneGroup(t *testing.T) {
	_, err := ParseGroup("a=1 b=1 c=1 d=1 e=1 f=1 g=1 h=1 i=1")
	refused(t, err, "the most is 8")
}
