package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestPlacementRegistryOwnership(t *testing.T) {
	rule := invariantstest.Rule(t, forbiddencalls.Family, "worker-placement-boundaries")
	const source = `package workerplacement
import files "os"
import "syscall"
type Registry struct{}
func mutate() {}
func save() { _ = files.Remove("registry") }
func reserve() { mutate(); save(); Registry{}.dropFolder() }
func (Registry) dropFolder() { save() }
func ForgetBranch() { forget() }
func forget() { mutate(); removeUnusedFolder(); Registry{}.dropFolder() }
func removeUnusedFolder() { var r *files.Root; _ = r.Remove("file"); removeEmptyFolder() }
func removeEmptyFolder() { _ = syscall.Rmdir("folder") }
func Purge() { mutate(); purgeContents() }
func purgeContents() { var r *files.Root; _ = r.RemoveAll("child") }
func openPrivateFolder() { _, _ = files.OpenRoot("folder") }
func markerIn() {}
func OpenFolder() { openPrivateFolder(); markerIn() }
type Folder struct{}
func (Folder) initialize() { removeFirstWrite() }
func removeFirstWrite() { removeEmptyFolder() }
type unrelated struct{}
func (unrelated) dropFolder() {}
func valid() { unrelated{}.dropFolder() }
`
	const workspace = `package workspace
import files "os"
import "github.com/lycaon/lycaon/internal/filelock"
func CopyTreeExact() { _, _ = files.OpenRoot("copy") }
func removeBranchMetadata(r *files.Root) { _ = r.RemoveAll("job") }
var _ = filelock.Unlock
`
	evaluate := func(t *testing.T, ownerExtra, leaseExtra string) invariants.Result {
		t.Helper()
		files := map[string]string{
			"lycaon/internal/workerplacement/folder.go": source + ownerExtra,
			"lycaon/internal/workspace/lease.go":        workspace + leaseExtra,
			"lycaon/internal/filelock/lock.go":          "package filelock\nfunc Open() {}\nfunc Unlock() {}",
		}
		return invariants.Evaluate(invariantstest.Fixture(t, files), rule)
	}
	for _, tc := range []struct {
		name, extra string
		want        invariantstest.Outcome
		count       int
		owner       string
	}{
		{"owners", "", invariantstest.Passes, 0, ""},
		{"outside lock", "func bypass() { save() }", invariantstest.Violates, 1, "bypass"},
		{"drop folder", "func bypass() { Registry{}.dropFolder() }", invariantstest.Violates, 1, "bypass"},
		{"indirect removal", "var erase = files.RemoveAll", invariantstest.Violates, 1, "<package>"},
		{"root removal", "func bypass(r *files.Root) { _ = r.Remove(\"x\") }", invariantstest.Violates, 1, "bypass"},
		{"root recursion", "var erase = (*files.Root).RemoveAll", invariantstest.Violates, 1, "<package>"},
		{"second writer", "func bypass() { mutate() }", invariantstest.Violates, 1, "bypass"},
		{"second release", "func bypass() { removeUnusedFolder() }", invariantstest.Violates, 1, "bypass"},
		{"empty directory", "func bypass() { removeEmptyFolder() }", invariantstest.Violates, 1, "bypass"},
		{"unmarked folder", "func bypass() { removeFirstWrite() }", invariantstest.Violates, 1, "bypass"},
		{"unchecked open", "var open = files.OpenRoot", invariantstest.Violates, 1, "<package>"},
		{"unchecked directory", "var open = openPrivateFolder", invariantstest.Violates, 1, "<package>"},
		{"unchecked marker", "var read = markerIn", invariantstest.Violates, 1, "<package>"},
		{"unchecked purge", "var clear = purgeContents", invariantstest.Violates, 1, "<package>"},
		{"directory removal", "var erase = syscall.Rmdir", invariantstest.Violates, 1, "<package>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := evaluate(t, tc.extra, "")
			invariantstest.Expect(t, result, tc.want, tc.count)
			if tc.want == invariantstest.Violates {
				col := result.Violations[0].Column
				if col <= 0 {
					t.Fatalf("expected non-zero column for workerplacement/folder.go:24")
				}
				invariantstest.ExpectSite(t, result.Violations, "lycaon/internal/workerplacement/folder.go", 24, col, invariants.ID{Call: "check", Finding: "violation", Key: "internal/workerplacement/folder.go:" + tc.owner})
			}
		})
	}
	for _, call := range []string{"files.RemoveAll", "files.OpenRoot", "(*files.Root).RemoveAll", "filelock.Open"} {
		t.Run(call, func(t *testing.T) {
			result := evaluate(t, "", "var bypass = "+call)
			invariantstest.Expect(t, result, invariantstest.Violates, 1)
			col := result.Violations[0].Column
			if col <= 0 {
				t.Fatalf("expected non-zero column for workspace/lease.go:7")
			}
			invariantstest.ExpectSite(t, result.Violations, "lycaon/internal/workspace/lease.go", 7, col, invariants.ID{Call: "check", Finding: "violation", Key: "internal/workspace/lease.go:<package>"})
		})
	}
}
