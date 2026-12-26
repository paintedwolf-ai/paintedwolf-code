package confine

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSBPLPathRuleWriterAndCodec(t *testing.T) {
	t.Parallel()

	var w sbplPathRuleWriter
	special := `/tmp/a${x-$(echo 1)}9/"quote"\back` + "\n" + `[a](a)$b`
	sub := w.subpath(special)
	if sub != `(subpath (param "P0"))` {
		t.Fatalf("subpath = %q, want (subpath (param \"P0\"))", sub)
	}
	lit := w.literal(special)
	if lit != `(literal (param "P0"))` {
		t.Fatalf("literal duplicate = %q, want reuse of P0", lit)
	}
	other := w.literal("/tmp/other")
	if other != `(literal (param "P1"))` {
		t.Fatalf("second literal = %q, want P1", other)
	}
	if len(w.params) != 4 || w.params[0] != "P0" || w.params[1] != special || w.params[2] != "P1" || w.params[3] != "/tmp/other" {
		t.Fatalf("unexpected params = %q", w.params)
	}

	p := sbplProfile{Source: "(version 1)\n(allow file-write* " + sub + ")\n", Params: w.params}
	encoded, err := p.encode()
	testutil.FailErr(t, "encode", err)
	decoded, err := decodeSBPLProfile([]byte(encoded))
	testutil.FailErr(t, "decode", err)
	if decoded.Source != p.Source || len(decoded.Params) != len(p.Params) {
		t.Fatalf("round-trip mismatch: got %+v, want %+v", decoded, p)
	}

	expanded := decoded.expandForInspection()
	if !strings.Contains(expanded, "(subpath "+sbplString(special)+")") {
		t.Fatalf("expanded profile missing quoted literal: %s", expanded)
	}
	if got := (sbplProfile{Source: "(version 1)\n"}).expandForInspection(); got != "(version 1)\n" {
		t.Fatalf("empty-param expand = %q", got)
	}

	for _, bad := range []struct {
		name string
		raw  string
	}{
		{"invalid json", "{"},
		{"empty source", `{"source":""}`},
		{"odd params", `{"source":"(version 1)\n","params":["P0"]}`},
	} {
		if _, err := decodeSBPLProfile([]byte(bad.raw)); err == nil {
			t.Errorf("decodeSBPLProfile(%s) succeeded, want error", bad.name)
		}
	}
}

func TestRenderSeatbeltProfileKeepsSpecialPathsOutOfSource(t *testing.T) {
	t.Parallel()

	root := fspath.CanonicalPath(t.TempDir())
	special := filepath.Join(root, "a${x-$(echo 1)}9")
	c := Confinement{
		Roots:         []string{root},
		ReadOnlyRoots: []string{special},
		Network:       NetworkDeny,
	}
	p, err := renderSeatbeltProfile(c, socketref.Adapter{CommandEndpoint: false})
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
