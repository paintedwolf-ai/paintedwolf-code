package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestPlacementRegistryOwnership(t *testing.T) {
	rule := invariantstest.Rule(t, forbiddencalls.Family, "worker-placement-ownership")
	const source = `package workerplacement
import files "os"
import "syscall"
type Registry struct{}
func mutate() {}
func save() { _ = files.Remove("registry") }
func reserve() { mutate(); save() }
func (Registry) dropFolder() { save() }
func ForgetBranch() { forget() }
func forget() { mutate(); removeUnusedFolder(); Registry{}.dropFolder() }
func removeUnusedFolder() { var r *files.Root; _ = r.Remove("file"); removeEmptyFolder() }
func removeEmptyFolder() { _ = syscall.Rmdir("folder") }
func Purge() { mutate(); _ = files.RemoveAll("folder") }
type Folder struct{}
func (Folder) initialize() { removeFirstWrite() }
func removeFirstWrite() { removeEmptyFolder() }
type unrelated struct{}
func (unrelated) dropFolder() {}
func valid() { unrelated{}.dropFolder() }
`
	for _, tc := range []struct {
		name, extra string
		want        invariantstest.Outcome
		count       int
	}{
		{"owners", "", invariantstest.Passes, 0},
		{"outside lock", "func bypass() { save() }", invariantstest.Violates, 1},
		{"drop folder", "func bypass() { Registry{}.dropFolder() }", invariantstest.Violates, 1},
		{"indirect removal", "var erase = files.RemoveAll", invariantstest.Violates, 1},
		{"root removal", "func bypass(r *files.Root) { _ = r.Remove(\"x\") }", invariantstest.Violates, 1},
		{"root recursion", "var erase = (*files.Root).RemoveAll", invariantstest.Violates, 1},
		{"second writer", "func bypass() { mutate() }", invariantstest.Violates, 1},
		{"second release", "func bypass() { removeUnusedFolder() }", invariantstest.Violates, 1},
		{"empty directory", "func bypass() { removeEmptyFolder() }", invariantstest.Violates, 1},
		{"unmarked folder", "func bypass() { removeFirstWrite() }", invariantstest.Violates, 1},
		{"directory removal", "var erase = syscall.Rmdir", invariantstest.Violates, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{"lycaon/internal/workerplacement/folder.go": source + tc.extra}
			result := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
			invariantstest.Expect(t, result, tc.want, tc.count)
			if tc.want == invariantstest.Violates {
				invariantstest.ExpectSite(t, result.Violations, "internal/workerplacement/folder.go", 20, "")
			}
		})
	}
}
