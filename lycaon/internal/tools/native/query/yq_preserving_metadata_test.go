package query

import (
	"strings"
	"testing"

	"github.com/mikefarah/yq/v4/pkg/yqlib"
)

// TestYqPreservingLosslessEditsAndRefusals verifies same-format preserving edits:
//   - Duplicate YAML keys are refused before mutation.
//   - Explicit leading `---` markers survive same-format YAML edits.
//   - Filtered multi-document YAML keeps the surviving document's own comments.
//   - Legitimate no-ops (`.`) succeed without mutating bytes.
//   - Unsupported metadata-only or key-reordering requests (`sort_keys(.)`,
//     `line_comment =`, `style = "double"`, `tag = "!custom"`, `anchor = "anc"`)
//     are refused as JQ_EDIT_LOSSY instead of silently succeeding while dropping
//     the requested change.
//   - Duplicate candidate mapping keys are refused rather than collapsed.
func TestYqPreservingLosslessEditsAndRefusals(t *testing.T) {
	leadingYAML := "---\n# keep header\nsecond: 2\nfirst: 1\n"
	multiYAML := "# doc zero comment\nname: first\n---\n# doc one comment\nname: second\n"
	dupYAML := "outer:\n  k: 1\n  k: 2\n"
	plainYAML := "b: plain\na: 'quoted'\n"
	jsonOrder := "{\"b\":1,\"a\":2}\n"

	h := newHarness(t, map[string]string{
		"leading.yaml": leadingYAML,
		"multi.yaml":   multiYAML,
		"dup.yaml":     dupYAML,
		"plain.yaml":   plainYAML,
		"order.json":   jsonOrder,
	})

	// 1. Duplicate YAML keys refused before mutation.
	h.exec("", "yq", "-i", ".outer.k = 3", "dup.yaml").refused(t, "duplicate yaml key", "JQ_EDIT_LOSSY")
	if h.disk("dup.yaml") != dupYAML {
		t.Fatalf("dup.yaml mutated despite refusal: %q", h.disk("dup.yaml"))
	}

	// 2. Explicit leading `---` marker and key order preserved on value edit.
	h.exec("", "yq", "-i", ".first = 9", "leading.yaml").expect(t, "leading marker value edit", "", 0)
	gotLeading := h.disk("leading.yaml")
	if !strings.HasPrefix(gotLeading, "---\n") || !strings.Contains(gotLeading, "# keep header") || strings.Index(gotLeading, "second: 2") > strings.Index(gotLeading, "first: 9") {
		t.Fatalf("leading marker, comment, or key order lost: %q", gotLeading)
	}

	// 3. Legitimate no-op succeeds without changing bytes.
	beforeNoop := h.disk("leading.yaml")
	h.exec("", "yq", "-i", ".", "leading.yaml").expect(t, "legitimate no-op", "", 0)
	if h.disk("leading.yaml") != beforeNoop {
		t.Fatalf("legitimate no-op altered bytes: %q != %q", h.disk("leading.yaml"), beforeNoop)
	}

	// 4. Filtered multi-document YAML preserves doc 1's own comment (not doc 0's).
	h.exec("", "yq", "-i", `select(.name == "second") | .name = "updated"`, "multi.yaml").expect(t, "filtered multi-doc", "", 0)
	gotMulti := h.disk("multi.yaml")
	if strings.Contains(gotMulti, "# doc zero comment") {
		t.Fatalf("filtered multi-doc stole doc 0 comment: %q", gotMulti)
	}
	if !strings.Contains(gotMulti, "# doc one comment") || !strings.Contains(gotMulti, "name: updated") {
		t.Fatalf("filtered multi-doc lost doc 1 comment or value: %q", gotMulti)
	}

	// 5. Unsupported metadata / key-order / output-anchor edits are refused instead of silently dropped.
	for _, tc := range []struct {
		file string
		expr string
	}{
		{"plain.yaml", `sort_keys(.)`},
		{"plain.yaml", `.b line_comment = "added"`},
		{"plain.yaml", `.b style = "double"`},
		{"plain.yaml", `.b tag = "!custom"`},
		{"plain.yaml", `.b anchor = "anc"`},
		{"order.json", `sort_keys(.)`},
	} {
		before := h.disk(tc.file)
		h.exec("", "yq", "-i", tc.expr, tc.file).refused(t, tc.file+" "+tc.expr, "JQ_EDIT_LOSSY")
		if h.disk(tc.file) != before {
			t.Fatalf("%s mutated despite JQ_EDIT_LOSSY for %q", tc.file, tc.expr)
		}
	}

	// 6. Normal value edit on single-quoted scalar preserves single quotes and key order.
	h.exec("", "yq", "-i", `.a = "updated"`, "plain.yaml").expect(t, "preserve single quote style", "", 0)
	gotPlain := h.disk("plain.yaml")
	if !strings.Contains(gotPlain, "a: 'updated'") || strings.Index(gotPlain, "b: plain") > strings.Index(gotPlain, "a: 'updated'") {
		t.Fatalf("scalar style or key order lost: %q", gotPlain)
	}
}

// TestCandidateOutputRejectsDuplicateKeysAndKeyMetadata verifies that duplicate
// candidate mapping keys and mapping-key anchors/custom tags are refused rather
// than silently collapsed or discarded.
func TestCandidateOutputRejectsDuplicateKeysAndKeyMetadata(t *testing.T) {
	dup := &yqlib.CandidateNode{
		Kind: yqlib.MappingNode,
		Tag:  "!!map",
		Content: []*yqlib.CandidateNode{
			{Kind: yqlib.ScalarNode, Tag: "!!str", Value: "k"},
			{Kind: yqlib.ScalarNode, Tag: "!!int", Value: "1"},
			{Kind: yqlib.ScalarNode, Tag: "!!str", Value: "k"},
			{Kind: yqlib.ScalarNode, Tag: "!!int", Value: "2"},
		},
	}
	if err := checkUnsupportedCandidateMetadata("yaml", "dup.yaml", nil, dup); err == nil {
		t.Fatal("expected duplicate candidate key refusal")
	}
	if _, err := candidateNodeToValue(dup); err == nil {
		t.Fatal("candidateNodeToValue must refuse duplicate mapping keys rather than collapsing them")
	}

	taggedKey := &yqlib.CandidateNode{
		Kind: yqlib.MappingNode,
		Tag:  "!!map",
		Content: []*yqlib.CandidateNode{
			{Kind: yqlib.ScalarNode, Tag: "!customKey", Value: "k"},
			{Kind: yqlib.ScalarNode, Tag: "!!str", Value: "v"},
		},
	}
	if err := checkUnsupportedCandidateMetadata("yaml", "tagged.yaml", nil, taggedKey); err == nil {
		t.Fatal("expected custom mapping key tag refusal")
	}
}
