package survey

import (
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

// A new source uses the same committed facts as the first question.
func TestWholeQuestionReadsEveryImport(t *testing.T) {
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	for _, total := range []int{1, maxUnreadFacts + 1} {
		t.Run(fmt.Sprint(total), func(t *testing.T) {
			root := t.TempDir()
			tc := testfixture.Context(root)
			tc.Identity.ProjectID = "p"
			for i := range total {
				writeSurveyFixtureFile(t, root, fmt.Sprintf("part%d.py", i), []byte("import decimal\n"))
			}
			catalog := sourcecatalog.New()
			defer func() { testutil.FailErr(t, "drain catalog", catalog.Drain(t.Context())) }()
			for range 2 {
				view, source, _ := scopedSource(t, root, tc)
				view.Catalog = catalog
				got, ok, err := source.LoadQuestion(t.Context(), []string{"imports"}, relation.Question{})
				testutil.FailErr(t, "all imports", err)
				if !ok || len(got.Tables["imports"]) != total {
					t.Fatalf("answered %t with %d of %d imports", ok, len(got.Tables["imports"]), total)
				}
			}
		})
	}
}
