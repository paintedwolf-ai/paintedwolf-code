package search

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

// A hunk's context is the innermost comment, literal or interpolation around
// it: code inside a template's substitution is code, whatever the node names.
func TestReplaceContextFollowsInnermostTextKind(t *testing.T) {
	src := "// old note\nconst s = `old ${old} text`;\nconst old_value = 1;\n"
	want := []api.SearchReplaceHunkContext{
		api.SearchReplaceContextCommentOrString,
		api.SearchReplaceContextCommentOrString,
		api.SearchReplaceContextCode,
		api.SearchReplaceContextCode,
	}
	var hunks []ReplaceHunk
	for at := 0; ; {
		i := strings.Index(src[at:], "old")
		if i < 0 {
			break
		}
		hunks = append(hunks, ReplaceHunk{start: at + i, Context: api.SearchReplaceContextCode})
		at += i + len("old")
	}
	classifyReplaceContexts(context.Background(), "a.js", src, hunks)
	if len(hunks) != len(want) {
		t.Fatalf("hunks = %d, want %d", len(hunks), len(want))
	}
	for i, h := range hunks {
		if h.Context != want[i] {
			t.Errorf("hunk %d at %d: %q, want %q", i, h.start, h.Context, want[i])
		}
	}
}
