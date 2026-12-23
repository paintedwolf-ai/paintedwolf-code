package fileoutline

import (
	"encoding/json"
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
