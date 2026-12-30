package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestSourceAnalysisDependencyDirection(t *testing.T) {
	t.Parallel()
	check := invariantstest.Rule(t, forbiddencalls.Family, "shared-source-analysis-is-independent-of-its-consumers")
	files := map[string]string{
		"lycaon/internal/repomap/tags.go":                 `package repomap; import _ "github.com/lycaon/lycaon/internal/token"`,
		"lycaon/internal/token/file.go":                   `package token; import "context"`,
		"lycaon/internal/sourceparse/parse.go":            `package sourceparse; import "github.com/lycaon/lycaon/internal/repomap"`,
		"lycaon/internal/tsparse/tree.go":                 `package tsparse`,
		"lycaon/internal/sourcegraph/graph/bind.go":       `package graph`,
		"lycaon/internal/sourceparse/query_test.go":       `package sourceparse; import _ "github.com/lycaon/lycaon/internal/howl/shell"`,
		"lycaon/internal/sourcecatalog/declindex/read.go": `package declindex; import "github.com/lycaon/lycaon/internal/sourceparse"`,
	}
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), check), invariantstest.Passes, 0)
	for file, seed := range map[string]struct{ code, reaches string }{
		"repomap/owner.go":          {`package repomap; import host "github.com/lycaon/lycaon/internal/tools"`, "internal/tools"},
		"token/effect_darwin.go":    {`package token; import . "github.com/lycaon/lycaon/internal/sourceeffect"`, "internal/sourceeffect"},
		"token/index_linux.go":      {`package token; import _ "github.com/lycaon/lycaon/internal/sourcecatalog/declindex"`, "internal/sourcecatalog/declindex"},
		"sourcegraph/graph/load.go": {`package graph; import "github.com/lycaon/lycaon/internal/howl/workspace"`, "internal/howl/workspace"},
	} {
		t.Run(file, func(t *testing.T) {
			t.Parallel()
			bad := invariantstest.With(files, map[string]string{"lycaon/internal/" + file: seed.code})
			result := invariants.Evaluate(invariantstest.Fixture(t, bad), check)
			invariantstest.Expect(t, result, invariantstest.Violates, 1)
			col := result.Violations[0].Column
			if col <= 0 {
				t.Fatalf("expected non-zero column for %s:1", file)
			}
			invariantstest.ExpectSite(t, result.Violations, "lycaon/internal/"+file, 1, col, invariants.ID{Call: "check", Finding: "violation", Key: "internal/" + file + ":" + seed.reaches})
		})
	}
}
