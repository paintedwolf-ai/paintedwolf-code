package workerruntime

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
)

func interruptedCopy(t *testing.T, f *engineFixture, name string) string {
	t.Helper()
	root := enginepaths.JobBranchDir(f.engine.BranchRoot, f.project, name)
	dir := enginepaths.MetaDirForBranchRoot(root)
	raw, err := os.ReadFile("testdata/interrupted-1.0.2.json")
	testutil.FailErr(t, "read released worker record", err)
	testutil.FailErr(t, "create interrupted record", os.MkdirAll(dir, 0o750))
	testutil.FailErr(t, "restore interrupted copy", os.WriteFile(filepath.Join(dir, "state.json"), raw, 0o600))
	return root
}

func TestRecoveryKeepsBackingWithoutItsWorkerTree(t *testing.T) {
	for _, route := range []string{"active", "detached", "rebuild", "destroy"} {
		t.Run(route, func(t *testing.T) {
			ctx := t.Context()
			f := newEngineFixture(t)
			root := interruptedCopy(t, f, "lost")
			backing := filepath.Join(enginepaths.MetaDirForBranchRoot(root), "backing")
			testutil.FailErr(t, "seed backing", os.MkdirAll(backing, 0o700))
			file := filepath.Join(backing, "kept")
			testutil.FailErr(t, "write backing", os.WriteFile(file, []byte("saved"), 0o600))
			release := func() error {
				switch route {
				case "destroy":
					return f.engine.Workspace.DestroyWorkerWorkspace(ctx, &workspace.Binding{ID: "lost", Root: root})
				case "rebuild":
					_, err := f.engine.Workspace.RebuildWorkerWorkspace(ctx, root, func(context.Context, workspace.SandboxLayout, string) error { return nil })
					return err
				}
				var live []string
				if route == "active" {
					live = []string{f.project}
				}
				_, err := f.engine.ReconcileWorkerSandboxes(ctx, live)
				return err
			}
			err := release()
			raw, readErr := os.ReadFile(file)
			if err == nil || readErr != nil || string(raw) != "saved" {
				t.Fatalf("before discovery release=%v backing=%q err=%v", err, raw, readErr)
			}
			testutil.FailErr(t, "settle with missing tree", f.boot().RecoverWorkerViews(ctx))
			testutil.FailErr(t, "release after discovery", release())
			if _, err := os.Stat(file); !os.IsNotExist(err) {
				t.Fatalf("backing after release: %v", err)
			}
		})
	}
}

func TestStartupAccountsForAllServingDirectories(t *testing.T) {
	for _, variant := range []string{"above", "below", "beside", "unreadable", "earlier", "later", "same name", "two live"} {
		t.Run(variant, func(t *testing.T) {
			ctx := t.Context()
			f := newEngineFixture(t)
			root := interruptedCopy(t, f, "initial")
			testutil.FailErr(t, "seed folder", os.MkdirAll(root, 0o750))
			record := func(project, view, target string, pid int) string {
				t.Helper()
				dir := filepath.Join(f.engine.BranchRoot, ".adapter", project, view)
				testutil.FailErr(t, "record connection", adapter.WriteRecordedConnection(dir, adapter.RecordedConnection{
					AdapterID: adapter.AdapterFUSELinux, ViewID: view, RootID: fixtureRootID, MountPath: target,
					FSName: "worker-" + view, DevMajorMinor: "0:999", Server: adapter.ProcessIdentity{PID: pid, Started: 1},
				}))
				return dir
			}
			const live = 1 << 30
			target, view := root, "rebuilt"
			switch variant {
			case "above":
				target = filepath.Dir(root)
			case "below":
				target = filepath.Join(root, "child")
			case "beside", "unreadable":
				target = root + "-other"
			case "earlier":
				record("a", "initial", root, live-1)
			case "later":
				record("z", "initial", root, live-1)
			case "same name":
				record("a", "initial", root, live-1)
				view = "initial"
			case "two live":
				record("a", "initial", root, live)
			}
			dir := record("m", view, target, live)
			if variant == "unreadable" {
				testutil.FailErr(t, "damage connection", filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
					if err != nil || entry.IsDir() {
						return err
					}
					return os.WriteFile(path, []byte("{"), 0o600)
				}))
			}
			f.script.onSettle = func(rec adapter.RecordedConnection) {
				f.script.disposition = adapter.ConnectionDetached
				if rec.Server.PID == live {
					f.script.disposition = adapter.ConnectionServerAlive
				}
			}
			testutil.FailErr(t, "discover connections", f.boot().RecoverWorkerViews(ctx))
			destroy := func() error {
				return f.engine.Workspace.DestroyWorkerWorkspace(ctx, &workspace.Binding{ID: "initial", Root: root})
			}
			if variant == "beside" {
				testutil.FailErr(t, "release unrelated folder", destroy())
				return
			}
			if err := destroy(); err == nil {
				t.Fatal("released despite unresolved connection")
			}
			if _, err := os.Stat(root); err != nil {
				testutil.FailErr(t, "retain folder", err)
			}
			if variant == "unreadable" {
				testutil.FailErr(t, "remove corrupt fixture", os.RemoveAll(dir))
			}
			f.script.onSettle = nil
			f.script.set(adapter.ConnectionDetached)
			testutil.FailErr(t, "settle on next start", f.boot().RecoverWorkerViews(ctx))
			testutil.FailErr(t, "release in same start", destroy())
		})
	}
}
