package jq

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/toolrejection"
)

// TestReview989YAMLDuplicateKeysRejectedAtEveryLevel verifies Item 7:
// duplicate mapping keys at root, nested mapping, and sequence-item levels are
// refused as JQ_EDIT_LOSSY (duplicate_key) before mutation, while distinct keys
// across different levels remain accepted.
func TestReview989YAMLDuplicateKeysRejectedAtEveryLevel(t *testing.T) {
	for _, tc := range []struct {
		name string
		yaml string
	}{
		{
			name: "root duplicate key",
			yaml: "a: 1\na: 2\n",
		},
		{
			name: "nested mapping duplicate key",
			yaml: "outer:\n  k: 1\n  k: 2\n",
		},
		{
			name: "sequence item mapping duplicate key",
			yaml: "items:\n  - id: 1\n    id: 2\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := OpenPreservingDocument("config.yaml", "yaml", tc.yaml)
			if err == nil || doc != nil {
				t.Fatalf("expected duplicate_key refusal for %q, got doc=%+v err=%v", tc.yaml, doc, err)
			}
			reject := toolrejection.AsToolReject(err)
			if reject == nil || reject.Code != "JQ_EDIT_LOSSY" || reject.Data["kind"] != "duplicate_key" {
				t.Fatalf("got err=%v (reject=%+v), want JQ_EDIT_LOSSY kind=duplicate_key", err, reject)
			}
		})
	}

	// Negative control: same key name at different levels is valid.
	valid := "k: 1\nnested:\n  k: 2\n"
	doc, err := OpenPreservingDocument("config.yaml", "yaml", valid)
	if err != nil || doc == nil {
		t.Fatalf("distinct levels must be accepted, got err=%v", err)
	}
}

// TestReview989YAMLLeadingMarkerAndMultiDocOrigin verifies Items 10-12:
// explicit leading `---` markers survive single-doc and multi-doc edits, and
// EncodeDocumentsWithLimit maps surviving documents to their true source origin
// (and renders synthetic -1 documents without stealing doc 0's comments).
func TestReview989YAMLLeadingMarkerAndMultiDocOrigin(t *testing.T) {
	t.Run("leading marker before content", func(t *testing.T) {
		src := "---\n# keep comment\nname: old\n"
		doc, err := OpenPreservingDocument("cfg.yaml", "yaml", src)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		out, err := doc.EncodeDocumentsWithLimit(".name = \"new\"", []DocumentValue{
			{Value: map[string]any{"name": "new"}, InputIndex: 0},
		}, 0)
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		if !strings.HasPrefix(out, "---\n") {
			t.Fatalf("explicit leading --- marker lost: %q", out)
		}
		if !strings.Contains(out, "# keep comment") || !strings.Contains(out, "name: new") {
			t.Fatalf("unexpected encoded output: %q", out)
		}
	})

	t.Run("filtered multi-doc keeps true origin comments", func(t *testing.T) {
		src := "# doc zero comment\nname: first\n---\n# doc one comment\nname: second\n"
		doc, err := OpenPreservingDocument("multi.yaml", "yaml", src)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		out, err := doc.EncodeDocumentsWithLimit("select(.name == \"second\")", []DocumentValue{
			{Value: map[string]any{"name": "updated"}, InputIndex: 1},
		}, 0)
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		if strings.Contains(out, "# doc zero comment") {
			t.Fatalf("filtered doc 1 stole doc 0 comment: %q", out)
		}
		if !strings.Contains(out, "# doc one comment") || !strings.Contains(out, "name: updated") {
			t.Fatalf("filtered doc 1 lost its own comment or value: %q", out)
		}
	})

	t.Run("synthetic doc index -1 does not steal doc 0 comments", func(t *testing.T) {
		src := "# doc zero comment\nname: first\n"
		doc, err := OpenPreservingDocument("single.yaml", "yaml", src)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		out, err := doc.EncodeDocumentsWithLimit("{\"fresh\": 1}", []DocumentValue{
			{Value: map[string]any{"fresh": 1}, InputIndex: -1},
		}, 0)
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		if strings.Contains(out, "# doc zero comment") {
			t.Fatalf("synthetic doc stole doc 0 comment: %q", out)
		}
	})
}
