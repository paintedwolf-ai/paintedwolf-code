package native

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func TestApplyAgentFileReportsRemainderWhenLastUnlinkFails(t *testing.T) {
	restore := fseffect.InjectAsideUnlinkFailureForTest()
	t.Cleanup(restore)

	dir := t.TempDir()
	abs := filepath.Join(dir, "sample.txt")
	testutil.FailErr(t, "write initial", os.WriteFile(abs, []byte("before\n"), 0o644))

	out := &tools.ToolInvocationOut{}
	tc := tools.ToolContext{
		Effects: tools.ToolEffectsContext{Out: out},
	}
	target := mutationTarget{
		Abs:      abs,
		Display:  "sample.txt",
		Location: fseffect.Location{Root: dir, Rel: "sample.txt"},
	}
	err := applyAgentFileAdmitted(t.Context(), tc, sourceview.Edited(abs), target, []byte("after\n"), []byte("before\n"), textfile.SHA256([]byte("before\n")), nil)
	testutil.FailErr(t, "applyAgentFileAdmitted should succeed when only final unlink fails", err)

	got, err := os.ReadFile(abs)
	testutil.FailErr(t, "read saved file", err)
	if string(got) != "after\n" {
		t.Fatalf("saved file = %q, want %q", string(got), "after\n")
	}

	fb := out.Facts.FeedbackFor(policycode.SaveRemainderLeft)
	if fb == nil {
		t.Fatal("expected SaveRemainderLeft feedback on ToolInvocationOut")
	}
	remainders, _ := fb.Details["remainder_paths"].([]string)
	if len(remainders) != 1 || !strings.Contains(filepath.Base(remainders[0]), ".paintedwolf-remove-") {
		t.Fatalf("remainder_paths = %v, want one .paintedwolf-remove-... path", remainders)
	}
	asideRaw, err := os.ReadFile(remainders[0])
	testutil.FailErr(t, "read remainder file", err)
	if string(asideRaw) != "before\n" {
		t.Fatalf("remainder content = %q, want %q", string(asideRaw), "before\n")
	}
}

func TestAgentStreamCommitReportsRemainderWhenLastUnlinkFails(t *testing.T) {
	restore := fseffect.InjectAsideUnlinkFailureForTest()
	t.Cleanup(restore)

	dir := t.TempDir()
	abs := filepath.Join(dir, "stream.txt")
	testutil.FailErr(t, "write initial", os.WriteFile(abs, []byte("old\n"), 0o644))

	out := &tools.ToolInvocationOut{}
	tc := tools.ToolContext{
		Effects: tools.ToolEffectsContext{Out: out},
	}
	_, err := applyAgentStream(t.Context(), tc, sourceview.Edited(abs), agentStreamRequest{
		Target: mutationTarget{Abs: abs, Display: "stream.txt", Location: fseffect.Location{Root: dir, Rel: "stream.txt"}},
		Source: bytes.NewReader([]byte("new\n")),
		Mode:   0o644,
	})
	testutil.FailErr(t, "applyAgentStream should succeed when only final unlink fails", err)

	fb := out.Facts.FeedbackFor(policycode.SaveRemainderLeft)
	if fb == nil {
		t.Fatal("expected SaveRemainderLeft feedback on ToolInvocationOut")
	}
	remainders, _ := fb.Details["remainder_paths"].([]string)
	if len(remainders) != 1 || !strings.Contains(filepath.Base(remainders[0]), ".paintedwolf-remove-") {
		t.Fatalf("remainder_paths = %v, want one .paintedwolf-remove-... path", remainders)
	}
}

type remainderEditorDocs struct {
	tools.EditorDocuments
	remainder string
}

func (r remainderEditorDocs) PreviewAgentEdits(_ context.Context, _ string, edits []tools.EditorDocumentEdit) ([]tools.EditorDocumentPreview, error) {
	return []tools.EditorDocumentPreview{{
		Before: tools.EditorDocumentText{ID: edits[0].DocumentID, Revision: edits[0].ExpectedRevision, Text: "before\n"},
		After:  edits[0].Content,
	}}, nil
}

func (r remainderEditorDocs) ApplyAgentEdit(_ context.Context, _ string, edit tools.EditorDocumentEdit) (tools.EditorDocumentApplied, error) {
	return tools.EditorDocumentApplied{
		Document:          tools.EditorDocumentText{ID: edit.DocumentID, Revision: edit.ExpectedRevision + 1, Text: edit.Content},
		Saved:             true,
		CommittedRevision: edit.ExpectedRevision + 1,
		Remainder:         r.remainder,
	}, nil
}

func (r remainderEditorDocs) AdvanceAgentRead(string, string, tools.EditorReadBases, tools.EditorDocumentEdit, tools.EditorDocumentText) {
}

func TestEditorDocumentPublicationDoorsReportRemainder(t *testing.T) {
	aside := "/workspace/.paintedwolf-remove-test123"
	docs := remainderEditorDocs{remainder: aside}

	t.Run("ApplyReviewedDocumentEdit", func(t *testing.T) {
		out := &tools.ToolInvocationOut{}
		tc := tools.ToolContext{
			Effects: tools.ToolEffectsContext{Out: out},
		}
		target := DocumentEditTarget{RootID: "r1", Path: "file.txt", Abs: "/workspace/file.txt"}
		edit := tools.EditorDocumentEdit{DocumentID: "doc-1", ExpectedRevision: 1, Content: "after\n"}
		_, applied, err := ApplyReviewedDocumentEdit(t.Context(), tc, sourceview.Edited(target.Abs), docs, target, edit, func() error { return nil })
		testutil.FailErr(t, "ApplyReviewedDocumentEdit", err)
		if applied.Remainder != aside {
			t.Fatalf("applied.Remainder = %q, want %q", applied.Remainder, aside)
		}
		fb := out.Facts.FeedbackFor(policycode.SaveRemainderLeft)
		if fb == nil {
			t.Fatal("expected SaveRemainderLeft feedback")
		}
		remainders, _ := fb.Details["remainder_paths"].([]string)
		if len(remainders) != 1 || remainders[0] != aside {
			t.Fatalf("remainder_paths = %v, want [%s]", remainders, aside)
		}
	})

	t.Run("landing publicationNote includes remainder", func(t *testing.T) {
		note := (landing{editor: true, saved: true, remainder: aside}).note()
		if !strings.Contains(note, aside) {
			t.Fatalf("landing note missing remainder %q: %s", aside, note)
		}
	})

	_ = projectpaths.Resolved{}
}
