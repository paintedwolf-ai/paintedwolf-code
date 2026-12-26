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
type Registry struct{}
func mutate() {}
func save() { _ = files.Remove("registry") }
func reserve() { mutate(); save() }
func (Registry) dropFolder() { save() }
func ForgetBranch() { forget() }
func forget() { mutate(); removeUnusedFolder(); Registry{}.dropFolder() }
func removeUnusedFolder() { _ = files.Remove("empty") }
func Purge() { mutate(); _ = files.RemoveAll("folder") }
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
		{"outside lock", "func bypass() { save(); Registry{}.dropFolder() }", invariantstest.Violates, 2},
		{"indirect removal", "var erase = files.RemoveAll", invariantstest.Violates, 1},
		{"second release", "func bypass() { mutate(); removeUnusedFolder() }", invariantstest.Violates, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{"lycaon/internal/workerplacement/folder.go": source + tc.extra}
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), tc.want, tc.count)
		})
	}
}
