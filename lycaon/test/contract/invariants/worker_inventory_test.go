package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestWorkerStartupDoesNotMeasure(t *testing.T) {
	rule := invariantstest.Rule(t, forbiddencalls.Family, "worker-startup-does-not-measure")
	const workspaceSrc = `package workspace
func ListJobTrees() {}
func MeasureJobTree() { measureJobTree() }
func measureJobTree() { measureDirAllocatedBytes() }
func measureDirAllocatedBytes() {}
`
	const retentionSrc = `package branchretention
import "github.com/lycaon/lycaon/internal/workspace"
func Sweep() { workspace.MeasureJobTree() }
func Inventory() { workspace.MeasureJobTree() }
`
	evaluate := func(t *testing.T, wsExtra, appExtra string) invariants.Result {
		t.Helper()
		files := map[string]string{
			"lycaon/internal/workspace/inventory.go":   workspaceSrc + wsExtra,
			"lycaon/internal/branchretention/sweep.go": retentionSrc,
		}
		if appExtra != "" {
			files["lycaon/internal/app/startup.go"] = appExtra
		}
		return invariants.Evaluate(invariantstest.Fixture(t, files), rule)
	}

	t.Run("allowed callers pass", func(t *testing.T) {
		result := evaluate(t, "", "")
		invariantstest.Expect(t, result, invariantstest.Passes, 0)
	})
	t.Run("startup calling MeasureJobTree violates", func(t *testing.T) {
		result := evaluate(t, "", "package app\nimport \"github.com/lycaon/lycaon/internal/workspace\"\nfunc RecoverWorkerViews() { workspace.MeasureJobTree() }\n")
		invariantstest.Expect(t, result, invariantstest.Violates, 1)
		invariantstest.ExpectSite(t, result.Violations, "lycaon/internal/app/startup.go", 3, 39, invariants.ID{Call: "check", Finding: "violation", Key: "internal/app/startup.go:RecoverWorkerViews"})
	})
	t.Run("ListJobTrees calling measureJobTree violates", func(t *testing.T) {
		result := evaluate(t, "func listHelper() { measureJobTree() }\n", "")
		invariantstest.Expect(t, result, invariantstest.Violates, 1)
		invariantstest.ExpectSite(t, result.Violations, "lycaon/internal/workspace/inventory.go", 6, 21, invariants.ID{Call: "check", Finding: "violation", Key: "internal/workspace/inventory.go:listHelper"})
	})
	t.Run("ListJobTrees calling measureDirAllocatedBytes violates", func(t *testing.T) {
		result := evaluate(t, "func listHelper() { measureDirAllocatedBytes() }\n", "")
		invariantstest.Expect(t, result, invariantstest.Violates, 1)
		invariantstest.ExpectSite(t, result.Violations, "lycaon/internal/workspace/inventory.go", 6, 21, invariants.ID{Call: "check", Finding: "violation", Key: "internal/workspace/inventory.go:listHelper"})
	})
}
