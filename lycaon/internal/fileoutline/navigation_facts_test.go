package fileoutline

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestAnalyzeTextInternalNavigationFactsExcludedFromWireJSON(t *testing.T) {
	src := []byte("package sample\n\nfunc Run(a int) int {\n\treturn helper(a)\n}\n")
	res := AnalyzeText(t.Context(), "sample.go", src)
	if res.Language != "go" || res.Source != "tree_sitter" {
		t.Fatalf("unexpected outline header: lang=%q source=%q", res.Language, res.Source)
	}
	if len(res.Symbols) != 1 || res.Symbols[0].Name != "Run" || res.Symbols[0].Line != 3 {
		t.Fatalf("existing outline symbols changed: %+v", res.Symbols)
	}
	if len(res.Definitions) != 1 || res.Definitions[0].NameLine != 3 || res.Definitions[0].FirstLine != 3 || res.Definitions[0].LastLine != 5 {
		t.Fatalf("definition spans = %+v, want NameLine=3 FirstLine=3 LastLine=5", res.Definitions)
	}
	if len(res.Calls) != 1 || res.Calls[0].Name != "helper" || res.Calls[0].Line != 4 {
		t.Fatalf("calls = %+v, want helper at line 4", res.Calls)
	}
	if len(res.Units) == 0 || len(res.Callables) != 1 {
		t.Fatalf("expected units and callables: units=%d callables=%d", len(res.Units), len(res.Callables))
	}

	raw, err := json.Marshal(res)
	testutil.FailErr(t, "marshal fileoutline.Result", err)
	text := string(raw)
	for _, forbidden := range []string{`"Calls"`, `"calls"`, `"Units"`, `"units"`, `"Callables"`, `"callables"`, `"Definitions"`, `"definitions"`, `"HeaderHash"`, `"BodyHash"`} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("published outline JSON leaked internal navigation field %s: %s", forbidden, text)
		}
	}
}

// Repeated runs share the process cache. Change basenames across runs
// while keeping identical basenames for aliases in the same run.
var projectionRun atomic.Uint64

func TestDeclarationAndNavigationCachePreservesProjection(t *testing.T) {
	run := projectionRun.Add(1)
	for _, order := range []string{"definition_first", "navigation_first", "concurrent"} {
		t.Run(order, func(t *testing.T) {
			src := []byte("package p\nfunc Caller() { target() }\n")
			base := fmt.Sprintf("%s_%d.go", order, run)
			name := t.TempDir() + "/" + base
			var parses atomic.Int32
			observe := tsparse.WithParseObserver(t.Context(), func(*gotreesitter.Language, []byte) { parses.Add(1) })
			ctx := repomap.WithAnalysisScope(observe, "root-1/revision-1")
			var decl, nav Result
			narrow := func() { decl = AnalyzeDeclarations(ctx, name, src) }
			full := func() { nav = AnalyzeText(ctx, name, src) }
			switch order {
			case "definition_first":
				narrow()
				full()
			case "navigation_first":
				full()
				narrow()
			default:
				var group sync.WaitGroup
				group.Go(full)
				group.Go(narrow)
				group.Wait()
			}
			if len(nav.Definitions) != 1 || len(nav.Calls) != 1 || nav.Calls[0].Name != "target" || len(nav.Callables) != 1 || len(nav.Units) == 0 {
				t.Fatalf("navigation lost structural facts: %+v", nav)
			}
			if decl.Parses == nil || !*decl.Parses || len(decl.Calls)+len(decl.Units)+len(decl.Callables) != 0 ||
				!reflect.DeepEqual(decl.Definitions, nav.Definitions) || !reflect.DeepEqual(decl.Symbols, nav.Symbols) {
				t.Fatalf("declaration disagrees with navigation: %+v", decl)
			}
			cold := parses.Load()
			if cold < 1 || cold > 2 || order == "definition_first" && cold != 2 || order == "navigation_first" && cold != 1 {
				t.Fatalf("unexpected host parse count %d", cold)
			}
			decl.Definitions[0].Name = "mutated"
			nav.Calls[0].Name = "mutated"
			other := repomap.WithAnalysisScope(observe, "root-2/revision-2")
			alias := "other/" + base
			d := AnalyzeDeclarations(other, alias, src)
			n := AnalyzeText(other, alias, src)
			if parses.Load() != cold || len(d.Calls)+len(d.Units)+len(d.Callables) != 0 || d.Definitions[0].Name != "Caller" || n.Calls[0].Name != "target" {
				t.Fatalf("warm detached facts damaged or reparsed: %+v %+v", d, n)
			}
			changed := AnalyzeDeclarations(other, alias, []byte("package p\nfunc Draft() {}\n"))
			if len(changed.Definitions) != 1 || changed.Definitions[0].Name != "Draft" || parses.Load() != cold+1 {
				t.Fatalf("changed contents reused earlier declarations: %+v", changed)
			}
		})
	}
}

func TestDeclarationOnlySkipsEmbeddedWorkAndRetainsParseFailures(t *testing.T) {
	var parses atomic.Int32
	ctx := tsparse.WithParseObserver(t.Context(), func(*gotreesitter.Language, []byte) { parses.Add(1) })
	src := []byte("<html><body><script>function caller(){ target() }</script></body></html>")
	run := projectionRun.Add(1)
	name := fmt.Sprintf("only_host_%d.html", run)
	d := AnalyzeDeclarations(ctx, name, src)
	if d.DefinitionError() != nil || parses.Load() != 1 || len(d.Calls)+len(d.Units)+len(d.Callables) != 0 {
		t.Fatalf("host-only parses=%d result=%+v", parses.Load(), d)
	}
	full := AnalyzeText(ctx, name, src)
	if full.DefinitionError() != nil || parses.Load() < 3 || len(full.Calls) == 0 {
		t.Fatalf("missing embedded navigation, parses=%d result=%+v", parses.Load(), full)
	}
	broken := AnalyzeDeclarations(ctx, fmt.Sprintf("broken_host_%d.go", run), []byte("package p\nfunc Bad( {\n"))
	if broken.Parses == nil || *broken.Parses || len(broken.Errors) == 0 {
		t.Fatalf("broken source admitted as complete: %+v", broken)
	}
}
