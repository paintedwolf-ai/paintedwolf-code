package survey

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/summarize"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/internal/tools/native/toolkit"
	"github.com/lycaon/lycaon/pkg/api"
)

// Summary windows carry structured identity when they can; the session folder
// only decides legacy display strings.
func TestResolveSummaryWindowPrefersStructuredIdentity(t *testing.T) {
	base := t.TempDir()
	primary, secondary := filepath.Join(base, "app"), filepath.Join(base, "den")
	testutil.FailErr(t, "mkdir roots", os.MkdirAll(primary, 0o750))
	testutil.FailErr(t, "mkdir roots", os.MkdirAll(secondary, 0o750))
	testutil.FailErr(t, "seed primary", os.WriteFile(filepath.Join(primary, "notes.txt"), []byte("primary\n"), 0o600))
	testutil.FailErr(t, "seed secondary", os.WriteFile(filepath.Join(secondary, "notes.txt"), []byte("secondary\n"), 0o600))
	tctx := testfixture.Context(primary)
	tctx.Source.Roots = []projectroot.RootRef{
		{ID: "primary", Label: "app", Path: primary, IsPrimary: true},
		{ID: "active", Label: "den", Path: secondary},
	}
	tctx.Source.ActiveRootID = "active"
	resolved, ok := resolveSummaryWindow(tctx, summarize.PackWindow{RootID: "active", ScopeRel: "notes.txt", Path: "@den/notes.txt"})
	if !ok || resolved.Root.ID != "active" || resolved.ScopeRel != "notes.txt" {
		t.Fatalf("structured window = %+v ok=%v", resolved, ok)
	}

	if _, ok := resolveSummaryWindow(tctx, summarize.PackWindow{RootID: "missing", ScopeRel: "notes.txt", Path: "notes.txt"}); ok {
		t.Fatal("unknown structured root resolved anyway")
	}

	if _, ok := resolveSummaryWindow(tctx, summarize.PackWindow{Path: "notes.txt"}); ok {
		t.Fatal("a window without root identity resolved by its display path")
	}
}

// summarizedDocument is one open file and whether it was counted as read.
type summarizedDocument struct {
	tools.EditorDocuments
	content string
	read    bool
}

func (d *summarizedDocument) OpenDocument(context.Context, string, sourcebranch.ID, string, string) (tools.EditorDocumentText, bool, error) {
	return tools.EditorDocumentText{ID: "document", Revision: 1, Text: "a\nb\n"}, true, nil
}

func (d *summarizedDocument) DraftFile(context.Context, string, string, int64) (tools.EditorDraftFile, error) {
	return tools.EditorDraftFile{Content: d.content, Bytes: []byte(d.content)}, nil
}

func (d *summarizedDocument) RememberAgentRead(string, string, tools.EditorDocumentText) {
	d.read = true
}

// A summary that shows a whole file is a read of it, whatever its line endings.
func TestASummaryOfAWholeFileIsARead(t *testing.T) {
	for name, content := range map[string]string{"lf": "a\nb\n", "crlf": "a\r\nb\r\n", "mixed": "a\r\nb\n"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			tctx := testfixture.Context(root)
			tctx.Identity.ProjectID = "project"
			tctx.Source.Roots = []projectroot.RootRef{{ID: "primary", Path: root, IsPrimary: true}}
			tctx.Source.SourceWorkspaceKind = api.SourceWorkspaceKindProject
			lines := toolkit.SplitLines(content)
			for end := 1; end <= len(lines); end++ {
				document := &summarizedDocument{content: content}
				tctx.Source.EditorDocuments = document
				rememberSummaryReads(t.Context(), tctx, []summarize.PackWindow{{RootID: "primary", ScopeRel: "a.txt", Path: "a.txt",
					StartLine: 1, EndLine: end, Body: hostmarker.FormatNumberedLines(lines[:end], 1)}})
				if document.read != (end == len(lines)) {
					t.Errorf("%d of %d lines: read=%v", end, len(lines), document.read)
				}
			}
		})
	}
}
