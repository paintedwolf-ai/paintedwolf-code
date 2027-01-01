package workerruntime

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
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
			testutil.FailErr(t, "record the folder no worker took", f.engine.Records.ReserveFolder(ctx, "lost"))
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

func TestRecoveryProtectsEachTargetEvenWhenARegistrationNamesAnotherWorker(t *testing.T) {
	for _, sibling := range []string{"0000-before", "zzzz-after"} {
		t.Run(sibling, func(t *testing.T) {
			ctx := t.Context()
			f := newEngineFixture(t)
			task := f.claimMountedWorker()
			older := f.liveView(task.WorkspaceRoot)
			target := interruptedCopy(t, f, sibling)
			testutil.FailErr(t, "create second worker", os.MkdirAll(target, 0o750))
			crossed := adapter.RecordedConnection{
				ViewID: task.ID, RootID: "crossed", AdapterID: adapter.AdapterFUSELinux, MountPath: target,
				FSName: "crossed", DevMajorMinor: "0:998", Server: adapter.ProcessIdentity{PID: 1 << 30, Started: 1},
			}
			testutil.FailErr(t, "add crossed registration", adapter.WriteRecordedConnection(older.RuntimeViewDir, crossed))
			f.script.set(adapter.ConnectionServerAlive)
			mgr := f.boot().Workspace
			_, err := mgr.RecoverWorkerViews(ctx)
			testutil.FailErr(t, "inventory views", err)
			remove := func() error {
				return mgr.DestroyWorkerWorkspace(ctx, &workspace.Binding{ID: sibling, Root: target})
			}
			if err := remove(); err == nil {
				t.Fatal("removed the other worker's serving folder")
			}
			id, found, err := f.engine.Recovery.LoadMountIdentity(task.ID, task.ID)
			if !found || err != nil || len(id.Connections) != 0 {
				t.Fatalf("adopted a mixed view: %+v found=%v err=%v", id, found, err)
			}
			f.script.set(adapter.ConnectionDetached)
			testutil.FailErr(t, "release after target settles", remove())
		})
	}
}

func TestStartupRetainsEveryUnsettledIdentityUntilRelease(t *testing.T) {
	for _, variant := range []string{"peer", "replaced peer", "registered replacement", "journal and foreign"} {
		t.Run(variant, func(t *testing.T) {
			ctx := t.Context()
			f := newEngineFixture(t)
			root := ""
			var dir string
			job := "interrupted"
			if variant == "registered replacement" || variant == "journal and foreign" {
				task := f.claimMountedWorker()
				job, root = task.ID, task.WorkspaceRoot
				dir = f.liveView(root).RuntimeViewDir
				if variant == "journal and foreign" {
					testutil.FailErr(t, "interrupt registration", f.engine.Recovery.RemoveMountIdentity(job, job))
				}
			} else {
				root = interruptedCopy(t, f, job)
				testutil.FailErr(t, "seed worker folder", os.MkdirAll(root, 0o750))
				dir = filepath.Join(f.engine.BranchRoot, ".adapter", "prior", "earlier")
			}
			record := func(dir, id, path string, started int64) {
				t.Helper()
				testutil.FailErr(t, "write connection", adapter.WriteRecordedConnection(dir, adapter.RecordedConnection{
					ViewID: filepath.Base(dir), RootID: id, MountPath: path, AdapterID: adapter.AdapterFUSELinux,
					FSName: id, DevMajorMinor: "0:333", Server: adapter.ProcessIdentity{PID: 1 << 30, Started: started},
				}))
			}
			switch variant {
			case "journal and foreign":
				record(filepath.Join(filepath.Dir(dir), "other"), "foreign", root, 1)
			case "peer", "replaced peer":
				record(dir, "first", filepath.Join(root, "a"), 1)
				record(dir, "second", filepath.Join(root, "b"), 1)
			}
			calls := make(map[string]int)
			f.script.onSettle = func(rec adapter.RecordedConnection) {
				calls[rec.RootID]++
				f.script.disposition = adapter.ConnectionServerAlive
				if rec.RootID == "first" || rec.RootID == "foreign" && calls[rec.RootID] > 1 {
					f.script.disposition = adapter.ConnectionDetached
				}
			}
			mgr := f.boot().Workspace
			_, err := mgr.RecoverWorkerViews(ctx)
			testutil.FailErr(t, "discover connection", err)
			remove := func() error {
				return mgr.DestroyWorkerWorkspace(ctx, &workspace.Binding{ID: job, Root: root})
			}
			if variant == "journal and foreign" {
				if err := remove(); err == nil || calls[fixtureRootID] == 0 {
					t.Fatalf("journal connection was forgotten: %v calls=%v", err, calls)
				}
			}
			f.script.onSettle = nil
			f.script.set(adapter.ConnectionDetached)
			if variant == "registered replacement" || variant == "replaced peer" {
				if variant == "registered replacement" {
					record(dir, fixtureRootID, root, 2)
				} else {
					record(dir, "first", filepath.Join(root, "a"), 2)
				}
				before := len(f.script.calls())
				if err := remove(); err == nil || len(f.script.calls()) != before {
					t.Fatalf("used a new identity: %v calls=%v", err, f.script.calls())
				}
				return
			}
			testutil.FailErr(t, "release after settlement", remove())
			if variant == "peer" && len(f.script.calls()) != 3 {
				t.Fatalf("settled a peer twice: %v", f.script.calls())
			}
		})
	}
}

func TestDiscoveryRetainsReadablePeersOfAnUnreadableConnection(t *testing.T) {
	for _, variant := range []string{"offline", "repair", "unchanged"} {
		t.Run(variant, func(t *testing.T) {
			ctx := t.Context()
			f := newEngineFixture(t)
			root := interruptedCopy(t, f, "lost")
			backing := filepath.Join(enginepaths.MetaDirForBranchRoot(root), "backing")
			testutil.FailErr(t, "seed backing", os.MkdirAll(backing, 0o700))
			file := filepath.Join(backing, "kept")
			testutil.FailErr(t, "write edit", os.WriteFile(file, []byte("saved"), 0o600))
			dir := filepath.Join(f.engine.BranchRoot, ".adapter", "project", "earlier")
			rec := adapter.RecordedConnection{
				AdapterID: adapter.AdapterFUSELinux, ViewID: "earlier", RootID: fixtureRootID, MountPath: filepath.Dir(root),
				FSName: "earlier", DevMajorMinor: "0:999", Server: adapter.ProcessIdentity{PID: 1 << 30, Started: 1},
			}
			testutil.FailErr(t, "record live peer", adapter.WriteRecordedConnection(dir, rec))
			files, err := os.ReadDir(filepath.Join(dir, "connections"))
			testutil.FailErr(t, "list connections", err)
			peer := filepath.Join(dir, "connections", files[0].Name())
			rec.RootID, rec.MountPath = "second", root+"-other"
			testutil.FailErr(t, "record sibling", adapter.WriteRecordedConnection(dir, rec))
			files, err = os.ReadDir(filepath.Dir(peer))
			testutil.FailErr(t, "list both records", err)
			bad := filepath.Join(filepath.Dir(peer), files[0].Name())
			if bad == peer {
				bad = filepath.Join(filepath.Dir(peer), files[1].Name())
			}
			raw, err := os.ReadFile(bad)
			testutil.FailErr(t, "save sibling", err)
			testutil.FailErr(t, "damage sibling", os.WriteFile(bad, []byte("{"), 0o600))
			f.script.set(adapter.ConnectionServerAlive)
			calls := make(map[string]int)
			f.script.onSettle = func(rec adapter.RecordedConnection) { calls[rec.RootID]++ }
			testutil.FailErr(t, "discover interrupted copy", f.engine.RecoverWorkerViews(ctx))
			if calls[fixtureRootID] != 1 || calls["second"] != 0 {
				t.Fatalf("initial settlement %v", calls)
			}
			destroy := func() error {
				return f.engine.Workspace.DestroyWorkerWorkspace(ctx, &workspace.Binding{ID: "lost", Root: root})
			}
			check := func() {
				t.Helper()
				err := destroy()
				got, readErr := os.ReadFile(file)
				if err == nil || readErr != nil || string(got) != "saved" {
					t.Fatalf("release=%v backing=%q err=%v", err, got, readErr)
				}
			}
			check()
			if variant == "offline" {
				testutil.FailErr(t, "take records offline", os.Rename(dir, dir+".held"))
				check()
			}
			if variant == "repair" {
				testutil.FailErr(t, "repair sibling", os.WriteFile(bad, raw, 0o600))
			}
			attempts := calls[fixtureRootID]
			f.script.set(adapter.ConnectionDetached)
			check()
			check()
			if calls[fixtureRootID] != attempts+1 || calls["second"] != 0 {
				t.Fatalf("settled peer or repaired file revisited: %v after %d", calls, attempts)
			}
			b, err := f.engine.Workspace.CreateWorkerWorkspace(ctx, t.TempDir(), "new")
			testutil.FailErr(t, "create a different worker", err)
			testutil.FailErr(t, "release new worker", f.engine.Workspace.DestroyWorkerWorkspace(ctx, b))
			if variant == "offline" {
				testutil.FailErr(t, "restore records", os.Rename(dir+".held", dir))
			}
			testutil.FailErr(t, "restore sibling before next boot", os.WriteFile(bad, raw, 0o600))
			testutil.FailErr(t, "restart with both records", f.boot().RecoverWorkerViews(ctx))
			if calls[fixtureRootID] != attempts+2 || calls["second"] != 1 {
				t.Fatalf("restart did not settle both connections: %v", calls)
			}
			testutil.FailErr(t, "release after restart", destroy())
			if _, err := os.Stat(file); !os.IsNotExist(err) {
				t.Fatalf("backing after release: %v", err)
			}
		})
	}
}

func TestWorkerRecoveryAcrossStateRootSpellings(t *testing.T) {
	for _, variant := range []string{"link first", "link second", "outside"} {
		for _, status := range []adapter.ConnectionDisposition{adapter.ConnectionServerAlive, adapter.ConnectionDetached} {
			t.Run(variant+"/"+string(status), func(t *testing.T) {
				ctx := t.Context()
				f := newEngineFixture(t)
				direct := f.dataRoot
				link := filepath.Join(t.TempDir(), "alias")
				testutil.FailErr(t, "link engine data", os.Symlink(direct, link))
				if variant == "link first" {
					f.dataRoot = link
					f.boot()
				}
				old := interruptedCopy(t, f, "earlier")
				target := filepath.Dir(old)
				if variant == "outside" {
					target = t.TempDir()
				}
				dir := filepath.Join(f.engine.BranchRoot, ".adapter", "project", "foreign")
				testutil.FailErr(t, "record serving connection", adapter.WriteRecordedConnection(dir, adapter.RecordedConnection{
					AdapterID: adapter.AdapterFUSELinux, ViewID: "foreign", RootID: fixtureRootID, MountPath: target,
					FSName: "foreign", DevMajorMinor: "0:999", Server: adapter.ProcessIdentity{PID: 1 << 30, Started: 1},
				}))
				f.dataRoot = direct
				if variant == "link second" {
					f.dataRoot = link
				}
				f.script.set(status)
				testutil.FailErr(t, "discover previous mount", f.boot().RecoverWorkerViews(ctx))
				root := enginepaths.JobBranchDir(f.engine.BranchRoot, f.project, "earlier")
				destroy := func() error {
					return f.engine.Workspace.DestroyWorkerWorkspace(ctx, &workspace.Binding{ID: "earlier", Root: root})
				}
				if status == adapter.ConnectionServerAlive {
					if err := destroy(); err == nil {
						t.Fatal("removed a worker under an unresolved mount")
					}
					f.script.set(adapter.ConnectionDetached)
				}
				testutil.FailErr(t, "release settled worker", destroy())
			})
		}
	}
}

func TestUnknownConnectionProtectsAWorkerWithOnlyARecoveryRecord(t *testing.T) {
	f := newEngineFixture(t)
	ctx := t.Context()
	const job = "earlier"
	c := f.engine.Recovery
	testutil.FailErr(t, "save journal", c.SaveWorkerJournal(recovery.WorkerLifecycleJournal{
		WorkerID: job, ViewID: job, ProjectID: "project", ActivePhase: recovery.PhasePreparation,
	}))
	testutil.FailErr(t, "save custody", c.AcquireClaim(recovery.RetentionClaim{
		ClaimID: "hold", WorkerID: job, Kind: recovery.ClaimUnresolvedSettlement, HolderID: job,
	}))
	dir := filepath.Join(f.engine.BranchRoot, ".adapter", "project", "foreign", "connections")
	testutil.FailErr(t, "seed directory", os.MkdirAll(dir, 0o700))
	path := filepath.Join(dir, "unknown.json")
	testutil.FailErr(t, "seed unknown", os.WriteFile(path, []byte("{"), 0o600))
	reports, err := f.boot().Workspace.RecoverWorkerViews(ctx)
	testutil.FailErr(t, "discover journal", err)
	j, err := c.LoadWorkerJournal(job)
	testutil.FailErr(t, "reload journal", err)
	claims := unresolvedClaims(t, f.engine, job)
	if len(reports) != 1 || reports[0].Disposition != recovery.RuntimeRefused || j.ActivePhase != recovery.PhasePreparation || len(claims) != 1 {
		t.Fatalf("reports=%+v phase=%v claims=%+v", reports, j.ActivePhase, claims)
	}
	m := f.engine.Workspace
	if _, err := m.CreateWorkerWorkspace(ctx, f.project, job); err == nil {
		t.Fatal("reused the old address")
	}
	b, err := m.CreateWorkerWorkspace(ctx, f.project, "fresh")
	testutil.FailErr(t, "provision fresh worker", err)
	testutil.FailErr(t, "release fresh worker", m.DestroyWorkerWorkspace(ctx, b))
	testutil.FailErr(t, "clear damaged record", os.Remove(path))
	testutil.FailErr(t, "recover after restart", f.boot().RecoverWorkerViews(ctx))
	if got := unresolvedClaims(t, f.engine, job); len(got) != 0 {
		t.Fatalf("claims after recovery: %+v", got)
	}
}
