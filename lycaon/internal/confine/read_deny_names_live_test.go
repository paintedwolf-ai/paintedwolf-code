package confine_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Every protected name is closed to the action wherever such a file lies in
// its folders, also below a workspace the rules reopen and in a folder the host
// cannot list. Files beside it, folders of that name and an approved file stay
// readable, and the host's verdict says what the kernel does.
func TestKernelRefusesProtectedNamesAnywhereBelowTheirFolders(t *testing.T) {
	helper := requireLiveBoundary(t)
	catalog, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "load protected names", err)
	names := catalog.ProtectedNames(sensitivepath.ModeRead)
	if len(names) == 0 {
		t.Fatal("the catalog protects no names")
	}
	layouts := append(restoredWorkspaces(), restoredWorkspace{"project", func(control string) (string, confine.Confinement) {
		workspace := filepath.Join(filepath.Dir(control), "project")
		return workspace, workspaceConfinement(workspace)
	}})
	for _, layout := range layouts {
		t.Run(layout.name, func(t *testing.T) {
			workspace, c := restoredWorkspaceFixture(t, layout)
			c.ReadDenyNames = confine.ReadDenyNames{Below: append([]string{workspace}, c.Roots...), Names: names}
			var probes []boundaryProbe
			add := func(path string, allowed bool) {
				writeFixtureFile(t, path)
				probes = append(probes, boundaryProbe{access: confine.AccessRead, path: path, want: confine.FloorVerdict{Allowed: allowed}})
			}
			unlistable := filepath.Join(workspace, "unlistable")
			for _, name := range names {
				file := strings.ReplaceAll(name, "*", "sample")
				for _, folder := range []string{workspace, filepath.Join(workspace, "deep", "er"), unlistable} {
					add(filepath.Join(folder, file), false)
				}
				add(filepath.Join(workspace, "named", file, "notes.txt"), true)
			}
			add(filepath.Join(workspace, "deep", "er", "notes.txt"), true)
			approved := filepath.Join(workspace, "approved", ".env")
			add(approved, true)
			c.ProtectedReadGrants = []confine.ProtectedPathGrant{confine.NewProtectedPathGrant(approved)}
			testutil.FailErr(t, "close folder to listing", os.Chmod(unlistable, 0o300))
			t.Cleanup(func() { _ = os.Chmod(unlistable, 0o700) })

			rules := confine.BoundaryOf(&c).Filesystem
			for i, permitted := range kernelPermits(t, helper, c, probes) {
				probe := probes[i]
				if permitted != probe.want.Allowed {
					t.Errorf("kernel allowed=%v for %s, want %v", permitted, probe.path, probe.want.Allowed)
				}
				if verdict := rules.Verdict(confine.AccessRead, probe.path); verdict.Allowed != probe.want.Allowed {
					t.Errorf("verdict %+v for %s, want allowed=%v", verdict, probe.path, probe.want.Allowed)
				}
			}

			for _, alias := range []string{"mv", "ln", "ln -s"} {
				other := filepath.Join(workspace, "alias-"+strings.ReplaceAll(alias, " ", ""))
				_, out := confinedRun(t, helper, c, "/bin/sh", "-c", alias+` "$1/.env" "$2" 2>/dev/null; cat "$2" 2>/dev/null; exit 0`, "sh", workspace, other)
				if strings.Contains(out, "fixture") {
					t.Errorf("%s makes a protected file readable under another name: %s", alias, out)
				}
			}
			late := filepath.Join(workspace, "late")
			_, out := confinedRun(t, helper, c, "/bin/sh", "-c", `mkdir "$1"; echo late-content >"$1/.env"; cat "$1/.env" 2>/dev/null; exit 0`, "sh", late)
			if strings.Contains(out, "late-content") {
				t.Errorf("a protected file that appears during the run is readable: %s", out)
			}
		})
	}
}
