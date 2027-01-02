package evidence_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/hostmarker"
)

func folderRead(roots evidence.CitationRoots, handle, path, line string) evidence.Record {
	content := hostmarker.FormatNumberedLines([]string{line}, 1)
	rec := evidence.BuildEvidenceRecord(roots, "read", map[string]any{"path": path},
		evidence.ToolOutput{Body: fmt.Sprintf(`{"path":%q,"content":%q,"offset":1,"end_line":1}`, path, content)})
	rec.Handle = handle
	return rec
}

// A citation with a handle names a file by folder and path, as one without a
// handle does: the same relative path of another folder is another file.
func TestHandleCitationKeepsTheProjectFolder(t *testing.T) {
	refs, _, _ := twoRoots(t)
	roots := evidence.CitationRoots{Roots: refs, ActiveRootID: "root-p"}
	search := evidence.BuildEvidenceRecord(roots, "grep", map[string]any{"pattern": "needle", "path": "@feature"},
		evidence.ToolOutput{Body: `{"matches":[{"path":"@feature/main.go","line":7,"content":"needle in the feature folder"}]}`})
	search.Handle = "grep#1"
	ledger := evidence.AssembleLedger([]evidence.Record{
		folderRead(roots, "read#1", "@feature/main.go", "package feature"),
		folderRead(roots, "read#2", "main.go", "package primary"),
		search,
	})
	for name, tc := range map[string]struct {
		handle   string
		claim    evidence.Triple
		wantPath string
		refused  bool
	}{
		"quoted line, other folder":  {handle: "read#1", claim: evidence.Triple{Path: "@feature/main.go", Line: 1, Excerpt: "package feature"}, wantPath: "@feature/main.go"},
		"line only, other folder":    {handle: "read#1", claim: evidence.Triple{Path: "@feature/main.go", Line: 1}, wantPath: "@feature/main.go"},
		"path only, other folder":    {handle: "read#1", claim: evidence.Triple{Path: "@feature/main.go"}, wantPath: "@feature/main.go"},
		"no path names the folder":   {handle: "read#1", claim: evidence.Triple{Line: 1, Excerpt: "package feature"}, wantPath: "@feature/main.go"},
		"moved line, other folder":   {handle: "read#1", claim: evidence.Triple{Path: "@feature/main.go", Line: 90, Excerpt: "package feature"}, wantPath: "@feature/main.go"},
		"search hit, other folder":   {handle: "grep#1", claim: evidence.Triple{Path: "@feature/main.go", Line: 7, Excerpt: "needle in the feature folder"}, wantPath: "@feature/main.go"},
		"session folder":             {handle: "read#2", claim: evidence.Triple{Path: "main.go", Line: 1, Excerpt: "package primary"}, wantPath: "main.go"},
		"session folder, labeled":    {handle: "read#2", claim: evidence.Triple{Path: "@main/main.go", Line: 1, Excerpt: "package primary"}, wantPath: "main.go"},
		"bare path, other folder":    {handle: "read#1", claim: evidence.Triple{Path: "main.go", Line: 1, Excerpt: "package feature"}, refused: true},
		"labeled path, wrong record": {handle: "read#2", claim: evidence.Triple{Path: "@feature/main.go", Line: 1, Excerpt: "package primary"}, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			got := evidence.ResolveObservation(roots, ledger, tc.handle, tc.claim)
			if tc.refused {
				if got.Verdict != evidence.VerdictUnverifiable || got.Reason != evidence.VerifyReasonSourcePath {
					t.Fatalf("resolution = %+v, want refused for its path", got)
				}
				return
			}
			if !got.Verdict.Grounded() || got.Path != tc.wantPath {
				t.Fatalf("resolution = %+v, want %s grounded", got, tc.wantPath)
			}
		})
	}
}

// Citations without a handle verify against the same folder-qualified key.
func TestPathCitationVerifiesInAnotherFolder(t *testing.T) {
	refs, _, _ := twoRoots(t)
	roots := evidence.CitationRoots{Roots: refs, ActiveRootID: "root-p"}
	ledger := evidence.AssembleLedger([]evidence.Record{folderRead(roots, "read#1", "@feature/main.go", "package feature")})
	// Nothing observed main.go in the session folder, so the bare path finds the
	// one file it can mean, with and without the handle.
	for _, path := range []string{"@feature/main.go", "main.go"} {
		claim := evidence.Triple{Path: path, Line: 1}
		for form, got := range map[string]evidence.Resolution{
			"path":   evidence.Resolve(roots, claim, ledger, ""),
			"handle": evidence.ResolveObservation(roots, ledger, "read#1", claim),
		} {
			if !got.Verdict.Grounded() || got.Handle != "read#1" || got.Path != "@feature/main.go" {
				t.Fatalf("%s citation of %s = %+v, want read#1 at @feature/main.go", form, path, got)
			}
		}
	}
	var tokens []string
	for _, cite := range evidence.ObservedCitations(ledger) {
		tokens = append(tokens, cite.Token)
	}
	if !slices.Equal(tokens, []string{"@feature/main.go:1"}) {
		t.Fatalf("observed citations = %v, want the folder named", tokens)
	}
}

func TestHandleCitationAcceptsBothFoldersOfOneRecord(t *testing.T) {
	refs, _, _ := twoRoots(t)
	roots := evidence.CitationRoots{Roots: refs, ActiveRootID: "root-p"}
	scan := evidence.BuildEvidenceRecord(roots, "scan_query", nil,
		evidence.ToolOutput{Body: `{"findings":[{"root_id":"root-p","locations":[{"uri":"main.go"}]},{"root_id":"root-s","locations":[{"uri":"main.go"}]}]}`})
	scan.Handle = "scan#1"
	ledger := evidence.AssembleLedger([]evidence.Record{scan})
	for _, path := range []string{"main.go", "@feature/main.go"} {
		if got := evidence.ResolveObservation(roots, ledger, "scan#1", evidence.Triple{Path: path}); !got.Verdict.Grounded() || got.Path != path {
			t.Fatalf("citation of %s = %+v, want grounded", path, got)
		}
	}
}
