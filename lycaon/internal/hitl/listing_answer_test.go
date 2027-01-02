package hitl_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/floortest"
)

// Listing a path says nothing about what stands there. The answer to it must
// reach a started program for a file as it does for a folder.
func TestAnAnswerAboutAListedPathReachesAStartedProgram(t *testing.T) {
	admissiontest.Enable(t)
	floortest.UseBundled(t)
	home := pathgrant.Canonical(t.TempDir())
	t.Setenv("HOME", home)
	testutil.FailErr(t, "create the folder", os.MkdirAll(filepath.Join(home, ".ssh", "keys"), 0o700))
	testutil.FailErr(t, "seed the file", os.WriteFile(filepath.Join(home, ".ssh", "id_ed25519"), []byte("fixture\n"), 0o600))
	for name, path := range map[string]string{"a file": "id_ed25519", "a folder": "keys", "nothing yet": "later"} {
		t.Run(name, func(t *testing.T) {
			listed := filepath.Join(home, ".ssh", path)
			subject, err := pathgrant.FileToolSubject("list_dir", listed, pathgrant.AccessRead, nil)
			testutil.FailErr(t, "name what the card shows", err)
			request := hitl.ActionConfineRequest(hitl.ActionConfineInputs{
				Roots:      []string{t.TempDir()},
				PathGrants: []pathgrant.Path{{Path: subject.Path, Access: subject.Access, Tree: subject.Folder}},
			})
			launch, ok := confine.ConfinementFor(request, "command")
			if !ok || launch == nil {
				t.Fatal("no boundary for the program")
			}
			if len(launch.Dropped.ProtectedReads) != 0 || !slices.ContainsFunc(launch.ProtectedReadGrants, func(grant confine.ProtectedPathGrant) bool {
				return fspath.PathEqual(grant.ApprovedPath, subject.Path)
			}) {
				t.Fatalf("the answer for %s does not reach the program: kept %+v, dropped %+v", listed, launch.ProtectedReadGrants, launch.Dropped.ProtectedReads)
			}
		})
	}
}
