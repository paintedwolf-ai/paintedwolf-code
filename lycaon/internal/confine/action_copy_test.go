package confine

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A boundary for a copy differs from the admitted one in one thing: a rule that
// names an entry anywhere does not hold in that copy. The admitted boundary, and
// every place outside the copy, keep their answers, and a refusal anywhere in the
// host's own workspace asks the person for nothing.
func TestTheBoundaryForACopyDiffersOnlyInTheCopy(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(t.TempDir(), "config"))
	workspace, err := NewActionWorkspace()
	testutil.FailErr(t, "make the workspace", err)
	project, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve the project", err)
	room, err := filepath.EvalSymlinks(workspace.Path())
	testutil.FailErr(t, "resolve the workspace", err)
	folder, beside := filepath.Join(workspace.Path(), "copy"), filepath.Join(workspace.Path(), "copy-2")
	for _, dir := range []string{folder, beside} {
		testutil.FailErr(t, "make "+dir, os.Mkdir(dir, 0o700))
	}
	var places []string
	for _, root := range []string{project, filepath.Join(room, "copy"), filepath.Join(room, "copy-2"), "/opt/example"} {
		for _, name := range []string{"held.txt", "sub/held.txt", "held.txt/below", "data/held.txt", "free.txt"} {
			places = append(places, filepath.Join(root, name))
		}
	}
	for pattern, anywhere := range map[string]bool{
		"held.txt": true, "held.*": true, "data": true, "data/": true, "/**/held.txt": true, "/**/**/held.*": true, "/**/sub/held.txt": true,
		"./held.txt": false, "data/**": false, "**/held.txt": false, project + "/**/held.txt": false, filepath.Join(room, "copy", "held.txt"): false,
	} {
		for _, asks := range []bool{true, false} {
			rules := pathrule.For(pattern, pathrule.FoldersIn(nil, project))
			for i := range rules {
				rules[i].Asks = asks
			}
			boundary := &Confinement{Roots: []string{project}, PathRules: rules, Workspaces: WorkspaceRoots{Action: workspace}}
			lease, err := BindAction(boundary, EgressCommand{ToolCallID: t.Name()})
			testutil.FailErr(t, "bind the action", err)
			inCopy, unchanged, err := lease.InCopy(folder)
			testutil.FailErr(t, "derive the boundary", err)
			testutil.FailErr(t, "check the boundary", unchanged())
			admitted, err := filesystemRules(*boundary)
			testutil.FailErr(t, "build the admitted rules", err)
			derived, err := filesystemRules(*inCopy)
			testutil.FailErr(t, "build the derived rules", err)
			for _, place := range places {
				for operation, access := range map[string]FilesystemAccess{"file-read-data": AccessRead, "file-write-create": AccessWrite} {
					_, was := admitted.heldBy(access, place)
					_, is := derived.heldBy(access, place)
					want := was && (!anywhere || !fspath.PathAtOrUnder(place, filepath.Join(room, "copy")))
					if is != want {
						t.Errorf("rule %q, %s of %s: held %t, admitted %t, want %t", pattern, operation, place, is, was, want)
					}
					if got := routeRefusal(admitted, operation, place, false); fspath.PathAtOrUnder(place, room) && (got.Recovery != RecoverNone || got.Grant != "") {
						t.Errorf("rule %q, %s of %s asks the person: %+v", pattern, operation, place, got)
					}
				}
			}
			if _, _, err := lease.InCopy(project); err == nil {
				t.Error("a folder outside the workspace passed for a copy")
			}
			lease.Close(t.Context())
			if unchanged() == nil {
				t.Error("the boundary outlives its action")
			}
		}
	}
	lease, err := BindAction(&Confinement{Roots: []string{project}, Workspaces: WorkspaceRoots{Action: workspace}}, EgressCommand{ToolCallID: t.Name()})
	testutil.FailErr(t, "bind the action", err)
	_, unchanged, err := lease.InCopy(beside)
	testutil.FailErr(t, "derive the boundary", err)
	testutil.FailErr(t, "move the copy away", os.Rename(beside, beside+".before"))
	testutil.FailErr(t, "put another there", os.Mkdir(beside, 0o700))
	if unchanged() == nil {
		t.Error("another folder passed for the copy")
	}
}

// An answer about a change opens the places of that change where a rule asks. What
// lies below or beside them, and every place a rule denies, stays as it was.
func TestTheBoundaryForAChangeDiffersOnlyInWhatWasApproved(t *testing.T) {
	project, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve the project", err)
	var places []string
	for _, name := range []string{"held.txt", "held.txt/below", "sub/held.txt", "data", "data/a.txt", "data/b.txt", "free.txt"} {
		places = append(places, filepath.Join(project, name))
	}
	approved, read := []string{places[0], places[3], places[4], places[6]}, []string{places[2]}
	for _, pattern := range []string{"held.txt", "./held.txt", "held.*", "data", "data/**", "**/*.txt"} {
		for _, asks := range []bool{true, false} {
			rules := pathrule.For(pattern, pathrule.FoldersIn(nil, project))
			for i := range rules {
				rules[i].Asks = asks
			}
			boundary := &Confinement{Roots: []string{project}, PathRules: rules}
			lease, err := BindAction(boundary, EgressCommand{ToolCallID: t.Name()})
			testutil.FailErr(t, "bind the action", err)
			changing, unchanged, err := lease.Approved(read, approved)
			testutil.FailErr(t, "derive the boundary", err)
			testutil.FailErr(t, "check the boundary", unchanged())
			admitted, err := filesystemRules(*boundary)
			testutil.FailErr(t, "build the admitted rules", err)
			derived, err := filesystemRules(*changing)
			testutil.FailErr(t, "build the derived rules", err)
			for _, place := range places {
				for _, access := range []FilesystemAccess{AccessRead, AccessWrite} {
					_, was := admitted.heldBy(access, place)
					_, is := derived.heldBy(access, place)
					open := slices.Contains(approved, place) || access == AccessRead && slices.Contains(read, place)
					if want := was && (!asks || !open); is != want {
						t.Errorf("rule %q that asks %t, access %v of %s: held %t, admitted %t, want %t", pattern, asks, access, place, is, was, want)
					}
				}
			}
			lease.Close(t.Context())
			if unchanged() == nil {
				t.Error("the boundary outlives its action")
			}
		}
	}
}
