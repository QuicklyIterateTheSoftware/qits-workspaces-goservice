package eventkeep

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

// The names the code publishes, read from its eventstream.Event and pending
// literals and its announce calls, are exactly the names keeps holds.
func TestEveryPublishedNameDeclaresAKeep(t *testing.T) {
	consts, used := map[string]string{}, []ast.Expr{}
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.ValueSpec:
				for i, id := range n.Names {
					if i < len(n.Values) && id.IsExported() { // as every event name is
						if lit, ok := n.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
							consts[id.Name], _ = strconv.Unquote(lit.Value)
						}
					}
				}
			case *ast.CompositeLit:
				var typ string
				switch t := n.Type.(type) {
				case *ast.Ident:
					typ = t.Name
				case *ast.SelectorExpr:
					typ = t.Sel.Name
				}
				for _, el := range n.Elts {
					if kv, ok := el.(*ast.KeyValueExpr); ok && (typ == "Event" || typ == "pending") {
						if key, ok := kv.Key.(*ast.Ident); ok && (key.Name == "Name" || key.Name == "name") {
							used = append(used, kv.Value)
						}
					}
				}
			case *ast.CallExpr:
				if sel, ok := n.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "announce" && len(n.Args) > 2 {
					used = append(used, n.Args[1])
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	published := map[string]bool{}
	for _, e := range used {
		switch e := e.(type) {
		case *ast.BasicLit:
			name, _ := strconv.Unquote(e.Value)
			published[name] = true
		case *ast.Ident: // a variable passing a name on is no const, and skipped
			if name, ok := consts[e.Name]; ok {
				published[name] = true
			}
		case *ast.SelectorExpr:
			if name, ok := consts[e.Sel.Name]; ok {
				published[name] = true
			}
		}
	}
	if got, want := slices.Sorted(maps.Keys(published)), slices.Sorted(maps.Keys(keeps)); !slices.Equal(got, want) {
		t.Errorf("published %v\nkeeps %v", got, want)
	}
}

// The bus sends a known name on with its keep, and refuses an unknown one.
func TestBus(t *testing.T) {
	inner := &testkit.Bus{}
	b := Bus{Inner: inner}
	for name, keep := range keeps {
		if !keep.Declared() {
			t.Errorf("%s declares no keep", name)
		}
		if _, err := b.Publish(t.Context(), eventstream.Event{Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.Publish(t.Context(), eventstream.Event{Name: "Unheard"}); err == nil {
		t.Error("an unknown name was published")
	}
}

// The tokens of each message are a measurement, not an event (qits-5566).
func TestTheTokensOfAMessageAreNoEvent(t *testing.T) {
	inner := &testkit.Bus{}
	if _, err := (Bus{Inner: inner}).Publish(t.Context(), eventstream.Event{Name: "AgentUsageRecorded"}); err == nil || len(inner.Snapshot()) != 0 {
		t.Errorf("AgentUsageRecorded was published (%v)", err)
	}
}
