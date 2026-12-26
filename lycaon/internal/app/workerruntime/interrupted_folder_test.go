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

func TestConnectionIndexUsesOnlyStartupIdentities(t *testing.T) {
	for _, variant := range []string{"detached", "replaced", "unreadable"} {
		t.Run(variant, func(t *testing.T) {
			ctx := t.Context()
			f := newEngineFixture(t)
			root := interruptedCopy(t, f, "interrupted")
			testutil.FailErr(t, "seed interrupted folder", os.MkdirAll(root, 0o750))
			runtimeDir := filepath.Join(f.engine.BranchRoot, ".adapter", "project", "older")
			rec := adapter.RecordedConnection{
				AdapterID: adapter.AdapterFUSELinux, ViewID: "older", RootID: fixtureRootID, MountPath: root,
				FSName: "older", DevMajorMinor: "0:999", Server: adapter.ProcessIdentity{PID: 1 << 30, Started: 1},
			}
			testutil.FailErr(t, "record older connection", adapter.WriteRecordedConnection(runtimeDir, rec))
			m := f.engine.Workspace
			destroy := func() error {
				return m.DestroyWorkerWorkspace(ctx, &workspace.Binding{ID: "interrupted", Root: root})
			}
			if err := destroy(); err == nil || len(f.script.calls()) != 0 {
				t.Fatalf("used connection before discovery: %v calls=%v", err, f.script.calls())
			}
			f.script.set(adapter.ConnectionServerAlive)
			testutil.FailErr(t, "discover serving connection", f.engine.RecoverWorkerViews(ctx))
			if len(f.script.calls()) != 1 {
				t.Fatalf("startup connections=%v", f.script.calls())
			}
			fresh, err := m.CreateWorkerWorkspace(ctx, f.project, "unrelated")
			testutil.FailErr(t, "create elsewhere", err)
			t.Cleanup(func() { _ = m.DestroyWorkerWorkspace(t.Context(), fresh) })
			live := rec
			live.ViewID, live.MountPath = "own", fresh.Root
			testutil.FailErr(t, "record later connection", adapter.WriteRecordedConnection(filepath.Join(filepath.Dir(runtimeDir), live.ViewID), live))
			f.script.set(adapter.ConnectionDetached)
			switch variant {
			case "replaced":
				rec.Server.Started++
				testutil.FailErr(t, "replace original", adapter.WriteRecordedConnection(runtimeDir, rec))
				if err := destroy(); err == nil || len(f.script.calls()) != 1 {
					t.Fatalf("used replacement: %v calls=%v", err, f.script.calls())
				}
				return
			case "unreadable":
				testutil.FailErr(t, "move directory", os.Rename(runtimeDir, runtimeDir+".held"))
				testutil.FailErr(t, "block reread", os.WriteFile(runtimeDir, []byte("x"), 0o600))
				if err := destroy(); err == nil {
					t.Fatal("removed with unreadable connection")
				}
				testutil.FailErr(t, "unblock", os.Remove(runtimeDir))
				testutil.FailErr(t, "restore record", os.Rename(runtimeDir+".held", runtimeDir))
			}
			testutil.FailErr(t, "release after detach", destroy())
			if got := f.script.calls(); len(got) != 2 || got[1] != "older" {
				t.Fatalf("settlement called for %v", got)
			}
		})
	}
}

func TestFailedDiscoveryBlocksUseUntilItCanReadAgain(t *testing.T) {
	ctx := t.Context()
	f := newEngineFixture(t)
	m := f.engine.Workspace
	root := interruptedCopy(t, f, "waiting")
	dir := filepath.Join(f.engine.BranchRoot, ".adapter")
	if _, err := os.Stat(dir); err == nil {
		testutil.FailErr(t, "move runtime root", os.Rename(dir, dir+".held"))
	}
	testutil.FailErr(t, "block discovery", os.WriteFile(dir, []byte("busy"), 0o600))
	if _, err := m.RecoverWorkerViews(ctx); err == nil {
		t.Fatal("discovery succeeded with inaccessible runtime root")
	}
	destroy := func() error {
		return m.DestroyWorkerWorkspace(ctx, &workspace.Binding{ID: "waiting", Root: root})
	}
	if err := destroy(); err == nil {
		t.Fatal("removed during failed discovery")
	}
	if _, err := m.CreateWorkerWorkspace(ctx, f.project, "new"); err == nil {
		t.Fatal("created during failed discovery")
	}
	testutil.FailErr(t, "unblock discovery", os.Remove(dir))
	if _, err := os.Stat(dir + ".held"); err == nil {
		testutil.FailErr(t, "restore runtime root", os.Rename(dir+".held", dir))
	}
	testutil.FailErr(t, "release after repair", destroy())
	b, err := m.CreateWorkerWorkspace(ctx, f.project, "new")
	testutil.FailErr(t, "create after repair", err)
	testutil.FailErr(t, "release new", m.DestroyWorkerWorkspace(ctx, b))
}
