package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/webresearch"
)

func TestRenderTypeScriptPreservesLiteralYAMLText(t *testing.T) {
	hint := "Use C:\\path\\to\\\"file\"\nsecond line\twith\u2028sep and <tag>&1"
	label := `Acme "Search" \ Pro`
	out, err := renderTypeScript([]webresearch.CatalogEntry{{
		ID:        "acme",
		Kind:      webresearch.ProviderKind("search"),
		Label:     label,
		Hint:      hint,
		TestQuery: "go \"quotes\" \\ test\nline2",
	}})
	testutil.FailErr(t, "renderTypeScript", err)

	src := string(out)
	for _, tc := range []struct {
		field string
		want  string
	}{
		{"label", label},
		{"hint", hint},
		{"test_query", "go \"quotes\" \\ test\nline2"},
	} {
		prefix := "    " + tc.field + ": "
		found := false
		for line := range strings.SplitSeq(src, "\n") {
			rest, ok := strings.CutPrefix(line, prefix)
			if !ok {
				continue
			}
			raw := strings.TrimSuffix(rest, ",")
			var decoded string
			testutil.FailErr(t, "decode TS literal for "+tc.field, json.Unmarshal([]byte(raw), &decoded))
			if decoded != tc.want {
				t.Fatalf("%s decoded = %q, want %q (raw=%s)", tc.field, decoded, tc.want, raw)
			}
			found = true
			break
		}
		if !found {
			t.Fatalf("rendered TS missing %s line:\n%s", tc.field, src)
		}
	}
}
