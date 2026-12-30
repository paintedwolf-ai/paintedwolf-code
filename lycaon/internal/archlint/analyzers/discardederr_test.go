package analyzers_test

import (
	"path/filepath"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/lycaon/lycaon/internal/archlint"
	"github.com/lycaon/lycaon/internal/archlint/analyzers"
	"github.com/lycaon/lycaon/internal/testutil"
)

// cleanDiscardedErrPackages lists packages verified to have zero discarded
// trailing errors from calls into this module. Packages are only added here;
// never remove a package or add per-line exceptions.
var cleanDiscardedErrPackages = []string{
	"./internal/app/...",
	"./internal/coordinator/grounding",
	"./internal/db",
	"./internal/session/checkpointcontrol",
	"./internal/session/postturn",
	"./internal/session/store",
	"./internal/watch",
}

func TestDiscardedErrFixture(t *testing.T) {
	t.Parallel()
	analysistest.Run(t, analysistest.TestData(), analyzers.DiscardedErr, "github.com/lycaon/lycaon/discardederrfixture")
}

func TestDiscardedErrCleanPackages(t *testing.T) {
	t.Parallel()
	lycaonRoot := filepath.Join(testutil.CheckoutRoot(t), "lycaon")
	findings, err := archlint.Vet(lycaonRoot, cleanDiscardedErrPackages, []*analysis.Analyzer{analyzers.DiscardedErr})
	testutil.FailErr(t, "archlint.Vet(DiscardedErr)", err)
	for _, f := range findings {
		t.Errorf("%s: %s", f.Pos, f.Message)
	}
}
