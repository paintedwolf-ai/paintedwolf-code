package sourceapi

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pagecursor"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/search"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	catalogtest "github.com/lycaon/lycaon/internal/testsetup/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSourceSearchCursorBindsScopeGenerationAndAddress(t *testing.T) {
	address := projectsource.SourceIndexEntry{RootID: "root", Path: "src/a.go"}
	scope := pagecursor.Scope("project", "", "query")
	raw, err := sourceSearchPages.EncodeAt(scope, 42, address)
	testutil.FailErr(t, "encode source cursor", err)
	got, err := decodeSourceSearchCursor(raw, scope, 42)
	testutil.FailErr(t, "decode source cursor", err)
	if got == nil || *got != address {
		t.Fatalf("address=%+v", got)
	}
	if _, err = decodeSourceSearchCursor(raw, scope, 43); !errors.Is(err, pagecursor.ErrExpired) {
		t.Fatalf("generation mismatch=%v, want expired", err)
	}
	if _, err = decodeSourceSearchCursor(raw, pagecursor.Scope("project", "", "other"), 42); !errors.Is(err, pagecursor.ErrInvalid) {
		t.Fatalf("other scope=%v, want invalid", err)
	}
}

func declarationQuery(pattern, projectID, root string, match projectsource.DeclarationMatch, hitCap int) projectsource.DeclarationSearchQuery {
	return projectsource.DeclarationSearchQuery{
		ProjectID: projectID,
		Roots:     []projectsource.DeclarationSearchRoot{{ID: "root", Path: root}},
		Pattern:   pattern,
		Match:     match,
		HitCap:    hitCap,
	}
}

func TestDeclarationSearchUsesExtraRowAsLimitProbe(t *testing.T) {
	searchMatches := func(count int) (int, bool, error) {
		t.Helper()
		root := t.TempDir()
		catalogtest.ControlRoot(t, root)
		for i := range count {
			name := filepath.Join(root, fmt.Sprintf("match-%02d.go", i))
			testutil.FailErr(t, "write definition match", os.WriteFile(name, []byte("package p\n\nfunc Target() {}\n"), 0o644))
		}
		testutil.FailErr(t, "await source index", catalogtest.AwaitIndex(t.Context(), sourcecatalog.Process(), "p1", sourcecatalog.Root{ID: "root", Path: root}))
		hits, coverage, err := searchDeclarations(t.Context(), declarationQuery("Target", "p1", root, projectsource.DeclarationMatchWholeWord, 3))
		return len(hits), coverage.Limited, err
	}

	count, limited, err := searchMatches(3)
	testutil.FailErr(t, "search exact cap", err)
	if limited || count != 3 {
		t.Fatalf("exact cap = (%d, limited %v), want (3, false)", count, limited)
	}

	count, limited, err = searchMatches(4)
	testutil.FailErr(t, "search over cap", err)
	if !limited || count != 3 {
		t.Fatalf("over cap = (%d, limited %v), want (3, true)", count, limited)
	}
}

func TestDeclarationSearchReportsColdCatalogAsPartial(t *testing.T) {
	root := t.TempDir()
	catalogtest.ControlRoot(t, root)
	testutil.FailErr(t, "write definition", os.WriteFile(filepath.Join(root, "target.go"), []byte("func Target() {}\n"), 0o600))
	release, err := backgroundwork.Process().Acquire(t.Context(), backgroundwork.Request{
		Lane: root, Volume: fspath.VolumesBelow(root).Of(root), Resources: []backgroundwork.Resource{backgroundwork.ResourceMetadata},
	})
	testutil.FailErr(t, "hold discovery admission", err)
	defer release()
	query := declarationQuery("Target", "cold-definition", root, projectsource.DeclarationMatchWholeWord, 3)
	query.Wall = search.BudgetInteractive.Wall()
	hits, partial, err := searchDeclarations(t.Context(), query)
	testutil.FailErr(t, "search cold definition", err)
	if len(hits) != 0 || partial.Limited || !partial.Incomplete() || len(partial.Gaps) != 1 || partial.Gaps[0].Reason != projectsource.DeclarationCatalogWarming || partial.Gaps[0].Count != 1 {
		t.Fatalf("cold definition hits=%d partial=%+v", len(hits), partial)
	}
}

func TestDeclarationSearchMatchModes(t *testing.T) {
	root := t.TempDir()
	catalogtest.ControlRoot(t, root)
	testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(root, "a.go"), []byte(
		"package a\n\nfunc ParseConfig() {}\n\nfunc parser() {}\n\nvar x = \".+\"\n"), 0o644))
	testutil.FailErr(t, "await source index", catalogtest.AwaitIndex(t.Context(), sourcecatalog.Process(), "modes", sourcecatalog.Root{ID: "root", Path: root}))
	lines := func(pattern string, match projectsource.DeclarationMatch) []string {
		t.Helper()
		hits, _, err := searchDeclarations(t.Context(), declarationQuery(pattern, "modes", root, match, 10))
		testutil.FailErr(t, "search "+pattern, err)
		out := make([]string, 0, len(hits))
		for _, hit := range hits {
			if hit.RootID != "root" || hit.Path != "a.go" {
				t.Fatalf("hit = %+v, want root-addressed a.go", hit)
			}
			out = append(out, hit.Snippet)
		}
		return out
	}
	if got := lines("parse", projectsource.DeclarationMatchSubstring); len(got) != 2 {
		t.Fatalf("substring hits = %q, want both parse lines ignoring case", got)
	}
	if got := lines("parse", projectsource.DeclarationMatchWholeWord); len(got) != 0 {
		t.Fatalf("whole-word hits = %q, want none", got)
	}
	if got := lines(".+", projectsource.DeclarationMatchSubstring); len(got) != 1 {
		t.Fatalf("literal hits = %q, want the one quoted line", got)
	}
	if got := lines(`P\w*C`, projectsource.DeclarationMatchRegexp); len(got) != 1 {
		t.Fatalf("case-sensitive expression hits = %q, want ParseConfig", got)
	}
}
