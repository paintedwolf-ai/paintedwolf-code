package privategit

import (
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Git publishes an object by linking its temporary file and removing the temporary name. Whichever
// of a Git file's names goes, the file stays usable through the others.
func TestAGitFileStaysUsableUnderItsRemainingName(t *testing.T) {
	const temporary, final = ".git/objects/tmp_obj", ".git/objects/final"
	for name, remove := range map[string]func(*layeredfs.Core, layeredfs.QualifiedPath) error{
		"removed": func(core *layeredfs.Core, path layeredfs.QualifiedPath) error { return core.Unlink(path, false) },
		"replaced": func(core *layeredfs.Core, path layeredfs.QualifiedPath) error {
			other := layeredfs.QualifiedPath{RootID: "primary", Rel: ".git/objects/other"}
			if _, err := core.WriteFile(other, []byte("other"), 0o644); err != nil {
				return err
			}
			return core.Rename(other, path)
		},
	} {
		for _, gone := range []string{temporary, final} {
			t.Run(name+" "+gone, func(t *testing.T) {
				fix := buildRichRepoFixture(t)
				mgr := newTestManager(t, fix.tmpDir)
				core := newMountedViewWithManager(t, mgr, "view-linked", fix.trunkDir)
				at := func(rel string) layeredfs.QualifiedPath {
					return layeredfs.QualifiedPath{RootID: "primary", Rel: rel}
				}
				_, err := core.WriteFile(at(temporary), []byte("first"), 0o644)
				testutil.FailErr(t, "write", err)
				_, err = core.Link(at(temporary), at(final))
				testutil.FailErr(t, "link", err)
				testutil.FailErr(t, "drop a name", remove(core, at(gone)))
				left := temporary
				if gone == temporary {
					left = final
				}
				if raw, err := core.ReadFile(at(left)); err != nil || string(raw) != "first" {
					t.Fatalf("the file under its other name: %q, %v", raw, err)
				}
				_, finish, _, err := PrepareManagerViewOperation(t.Context(), mgr, fix.trunkDir, "worker-view-linked")
				testutil.FailErr(t, "next Git operation", err)
				testutil.FailErr(t, "finish it", finish())
				if raw, err := core.ReadFile(at(left)); err != nil || string(raw) != "first" {
					t.Fatalf("the file after a Git operation: %q, %v", raw, err)
				}
			})
		}
	}
}
