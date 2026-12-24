package confine_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/testutil"
)

// writableProject is an ordinary project folder that the action may change.
func writableProject() restoredWorkspace {
	return restoredWorkspace{"project", func(control string) (string, confine.Confinement) {
		workspace := filepath.Join(filepath.Dir(filepath.Dir(control)), "project")
		c := workspaceConfinement(workspace)
		// A read root stays read-only, also inside a writable folder.
		c.ReadRoots = nil
		return workspace, c
	}}
}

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
	layouts := append(restoredWorkspaces(), writableProject())
	for _, layout := range layouts {
		t.Run(layout.name, func(t *testing.T) {
			workspace, c := restoredWorkspaceFixture(t, layout)
			c.ReadDenyNames = confine.ReadDenyNames{Below: append([]string{workspace}, c.Roots...), Names: names, Public: catalog.PublicFiles()}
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
			for _, public := range catalog.PublicFiles() {
				folder, file := filepath.Split(public)
				add(filepath.Join(workspace, "deep", public), true)
				add(filepath.Join(workspace, "other", file), false)
				add(filepath.Join(workspace, "not"+folder, file), false)
				add(filepath.Join(workspace, folder, "inner", file), false)
			}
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

			for i, alias := range []string{"mv", "ln", "ln -s", "mv", "ln", "ln -s"} {
				other := filepath.Join(workspace, "alias-"+strings.ReplaceAll(alias, " ", ""))
				if i >= 3 {
					other = filepath.Join(workspace, fmt.Sprintf("public-%d", i), catalog.PublicFiles()[0])
					testutil.FailErr(t, "create public folder", os.MkdirAll(filepath.Dir(other), 0o700))
				}
				_, out := confinedRun(t, helper, c, "/bin/sh", "-c", alias+` "$1/.env" "$2" 2>/dev/null; cat "$2" 2>/dev/null; exit 0`, "sh", workspace, other)
				if strings.Contains(out, "fixture") {
					t.Errorf("%s makes a protected file readable under another name: %s", alias, out)
				}
			}
			// Without this the refusals above could come from a read-only folder.
			ordinary := filepath.Join(workspace, "ordinary")
			writeFixtureFile(t, ordinary)
			if code, out := confinedRun(t, helper, c, "/bin/mv", ordinary, ordinary+"-moved"); code != 0 {
				t.Errorf("an ordinary file cannot be moved: exit %d: %s", code, out)
			}
			late := filepath.Join(workspace, "late")
			_, out := confinedRun(t, helper, c, "/bin/sh", "-c", `mkdir "$1"; echo late-content >"$1/.env"; cat "$1/.env" 2>/dev/null; exit 0`, "sh", late)
			if strings.Contains(out, "late-content") {
				t.Errorf("a protected file that appears during the run is readable: %s", out)
			}
		})
	}
}

// The rule is about the name, so it outlives the file: whatever another program
// puts there while the action runs is closed as well.
func TestKernelKeepsAProtectedNameClosedWhenItsFileIsReplaced(t *testing.T) {
	helper := requireLiveBoundary(t)
	catalog, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "load protected names", err)
	write := func(path, text string) error { return os.WriteFile(path, []byte(text), 0o600) }
	for name, replace := range map[string]func(folder, file, fresh string) error{
		"written in place": func(_, file, _ string) error { return write(file, "new-secret") },
		"renamed over":     func(_, file, fresh string) error { return os.Rename(fresh, file) },
		"exchanged":        func(_, file, fresh string) error { return exchangePaths(fresh, file) },
		"created anew": func(_, file, _ string) error {
			if err := os.Remove(file); err != nil {
				return err
			}
			return write(file, "new-secret")
		},
		"folder replaced": func(folder, file, fresh string) error {
			if err := os.Rename(folder, folder+"-old"); err != nil {
				return err
			}
			if err := os.Mkdir(folder, 0o700); err != nil {
				return err
			}
			return os.Rename(fresh, file)
		},
	} {
		t.Run(name, func(t *testing.T) {
			workspace, c := restoredWorkspaceFixture(t, writableProject())
			c.ReadDenyNames = confine.ReadDenyNames{Below: []string{workspace}, Names: catalog.ProtectedNames(sensitivepath.ModeRead)}
			folder := filepath.Join(workspace, "app")
			file, fresh := filepath.Join(folder, ".env"), filepath.Join(workspace, "fresh")
			ready, replaced := filepath.Join(workspace, "ready"), filepath.Join(workspace, "replaced")
			testutil.FailErr(t, "create folder", os.MkdirAll(folder, 0o700))
			testutil.FailErr(t, "write protected file", write(file, "old-secret"))
			testutil.FailErr(t, "write new content", write(fresh, "new-secret"))

			ended, changed := make(chan struct{}), make(chan error, 1)
			go func() {
				for {
					if _, err := os.Stat(ready); err == nil {
						err := replace(folder, file, fresh)
						if err == nil {
							err = write(replaced, "")
						}
						changed <- err
						return
					}
					select {
					case <-ended:
						changed <- os.ErrDeadlineExceeded
						return
					case <-time.After(10 * time.Millisecond):
					}
				}
			}()
			code, out := confinedRun(t, helper, c, "/bin/sh", "-c",
				`: >"$1"; n=0; until [ -e "$2" ] || [ $n -ge 600 ]; do sleep 0.05; n=$((n+1)); done; [ -e "$2" ] || exit 9; cat "$3" "$4"; exit 0`,
				"sh", ready, replaced, file, filepath.Join(folder+"-old", ".env"))
			close(ended)
			if err := <-changed; err != nil {
				t.Fatalf("replace the file during the run: %v; exit %d: %s", err, code, out)
			}
			if code != 0 || strings.Contains(out, "secret") {
				t.Errorf("exit %d, the action read: %s", code, out)
			}
		})
	}
}
