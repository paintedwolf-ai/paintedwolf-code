package confine

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSBPLPathRuleWriter(t *testing.T) {
	t.Parallel()

	var w sbplPathRuleWriter
	special := `/tmp/a${x-$(echo 1)}9/"quote"\back` + "\n" + `[a](a)$b`
	sub := w.pathRule(sbplSubpath, special)
	if sub != `(subpath (param "P0"))` {
		t.Fatalf("subpath = %q, want (subpath (param \"P0\"))", sub)
	}
	lit := w.pathRule(sbplLiteral, special)
	if lit != `(literal (param "P0"))` {
		t.Fatalf("literal duplicate = %q, want reuse of P0", lit)
	}
	other := w.pathRule(sbplLiteral, "/tmp/other")
	if other != `(literal (param "P1"))` {
		t.Fatalf("second literal = %q, want P1", other)
	}
	if len(w.params) != 4 || w.params[0] != "P0" || w.params[1] != special || w.params[2] != "P1" || w.params[3] != "/tmp/other" {
		t.Fatalf("unexpected params = %q", w.params)
	}

	var prefixed sbplPathRuleWriter
	prefixed.prefix = "L"
	if got := sandboxMarkerRule("", &prefixed); got != "" {
		t.Fatalf("empty marker rule = %q, want empty", got)
	}
	if got := sandboxMarkerRule("/tmp/mark", &prefixed); got != "(allow file-write-data (literal (param \"L0\")))\n" {
		t.Fatalf("marker rule = %q", got)
	}

	p := sbplProfile{Source: "(version 1)\n(allow file-write* " + sub + ")\n", Params: w.params}
	expanded := p.expandForInspection()
	if !strings.Contains(expanded, "(subpath "+sbplString(special)+")") {
		t.Fatalf("expanded profile missing quoted literal: %s", expanded)
	}
	if got := (sbplProfile{Source: "(version 1)\n"}).expandForInspection(); got != "(version 1)\n" {
		t.Fatalf("empty-param expand = %q", got)
	}
}

func TestRenderSeatbeltProfileKeepsSpecialPathsOutOfSource(t *testing.T) {
	t.Parallel()

	root := fspath.CanonicalPath(t.TempDir())
	special := filepath.Join(root, "a${x-$(echo 1)}9")
	c := Confinement{
		Roots:     []string{root},
		ReadRoots: []string{special},
		Network:   NetworkDeny,
	}
	p, err := renderSeatbeltProfile(c, socketref.Adapter{CommandEndpoint: false}, nil)
	testutil.FailErr(t, "renderSeatbeltProfile", err)
	if strings.Contains(p.Source, "${x-") {
		t.Fatalf("SBPL source must not embed path bytes directly:\n%s", p.Source)
	}
	found := false
	for i := 1; i < len(p.Params); i += 2 {
		if p.Params[i] == special {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("SBPL params missing %q", special)
	}
}
