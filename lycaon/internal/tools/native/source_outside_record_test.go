package native

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/testutil"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/pkg/api"
)

func installBundledProtectedPaths(t *testing.T) {
	t.Helper()
	cat, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "load bundled sensitivepath", err)
	prev := confine.SetProtectedObservationPathsSource(cat.ProtectedPaths)
	t.Cleanup(func() { confine.SetProtectedObservationPathsSource(prev) })
}

func TestOutsideWritesRecordInTheOutsideNamespace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the outside namespace covers host paths with a single root")
	}
	installBundledProtectedPaths(t)
	root := t.TempDir()
	tctx := nativefixture.Context(root)
	tctx.Identity.ProjectID = "proj-outside"
	tctx.Identity.WorkerJobID = "job-1"
	tctx.Source.SourceWorkspaceKind = api.SourceWorkspaceKindWorker
	tctx.Source.OutsideRoot = projectroot.OutsideRef("outside-root")

	in, change, ok := agentCommitInputs(tctx, agentMutation{
		Op: api.SourceChangeOpWrite, AbsPath: "/opt/pw-fixture/app.conf", FromAbsPath: "/opt/pw-fixture/app.conf.bak",
	})
	if !ok {
		t.Fatal("an outside write was not recorded")
	}
	if in.RootID != "outside-root" || in.Path != "opt/pw-fixture/app.conf" || in.FromPath != "opt/pw-fixture/app.conf.bak" {
		t.Fatalf("outside location = %q %q from %q", in.RootID, in.Path, in.FromPath)
	}
	if in.BranchID != sourcebranch.Trunk {
		t.Fatalf("a worker's outside write recorded on branch %q", in.BranchID)
	}
	if change.RootID != "outside-root" || change.AbsPath != "/opt/pw-fixture/app.conf" {
		t.Fatalf("outside change = %+v", change)
	}
}

func TestProjectPathsAndProgramTempStayOutOfTheOutsideNamespace(t *testing.T) {
	installBundledProtectedPaths(t)
	root := t.TempDir()
	tctx := nativefixture.Context(root)
	tctx.Identity.ProjectID = "proj-outside"
	tctx.Source.OutsideRoot = projectroot.OutsideRef("outside-root")

	if in, _, ok := agentCommitInputs(tctx, agentMutation{Op: api.SourceChangeOpWrite, AbsPath: filepath.Join(root, "main.go")}); !ok || in.RootID == "outside-root" {
		t.Fatalf("a project write recorded as %q (ok=%v)", in.RootID, ok)
	}
	tctx.Host.SessionScratchDir = t.TempDir()
	if in, _, ok := agentCommitInputs(tctx, agentMutation{Op: api.SourceChangeOpWrite, AbsPath: filepath.Join(tctx.Host.SessionScratchDir, "notes.md")}); !ok || in.RootID != "outside-root" {
		t.Fatalf("a scratch write recorded as %q (ok=%v)", in.RootID, ok)
	}
	if _, _, ok := agentCommitInputs(tctx, agentMutation{Op: api.SourceChangeOpWrite, AbsPath: filepath.Join(enginepaths.ProgramTempUnder(tctx.Host.SessionScratchDir), "a.o")}); ok {
		t.Fatal("a program temp write entered source history")
	}
	tctx.Source.OutsideRoot = projectroot.RootRef{}
	if _, _, ok := agentCommitInputs(tctx, agentMutation{Op: api.SourceChangeOpWrite, AbsPath: "/opt/pw-fixture/app.conf"}); ok {
		t.Fatal("an outside write recorded without an outside namespace")
	}
}

func TestNativeWriteToOutsideTargetsRecordsWhileProtectedStaysExcluded(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the outside namespace covers host paths with a single root")
	}
	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	xdgData := filepath.Join(home, "cfg-data")
	t.Setenv("XDG_DATA_HOME", xdgData)

	protectedVault := filepath.Join(home, "vault-root", "secrets")
	overlayDir := t.TempDir()
	overlayYAML := "version: 1\nlocations:\n  - id: synthetic-vault\n    title: Synthetic vault\n    mode: any\n    protected: true\n    paths: [" + protectedVault + "]\n"
	testutil.FailErr(t, "write overlay", os.WriteFile(filepath.Join(overlayDir, "paths.yaml"), []byte(overlayYAML), 0o600))
	cat, err := sensitivepath.Load(sensitivepath.Bundled(), sensitivepath.Dir(overlayDir))
	testutil.FailErr(t, "load sensitivepath", err)
	prevProtected := confine.SetProtectedObservationPathsSource(cat.ProtectedPaths)
	t.Cleanup(func() { confine.SetProtectedObservationPathsSource(prevProtected) })

	root := t.TempDir()
	tctx := nativefixture.Context(root)
	tctx.Identity.ProjectID = "proj-outside"
	tctx.Source.OutsideRoot = projectroot.OutsideRef("outside-root")

	for _, note := range []string{
		filepath.Join(home, "work-ordinary", "target-a", "note.txt"),
		filepath.Join(xdgData, "target-b", "note.txt"),
	} {
		testutil.FailErr(t, "mkdir user dir", os.MkdirAll(filepath.Dir(note), 0o700))
		in, _, ok := agentCommitInputs(tctx, agentMutation{Op: api.SourceChangeOpWrite, AbsPath: note})
		if !ok || in.RootID != "outside-root" {
			t.Fatalf("outside native write %s = (%q, %v), want outside-root", note, in.RootID, ok)
		}
	}

	protectedFile := filepath.Join(protectedVault, "token.dat")
	if _, _, ok := agentCommitInputs(tctx, agentMutation{Op: api.SourceChangeOpWrite, AbsPath: protectedFile}); ok {
		t.Fatal("protected catalog native write must not enter source history")
	}
	protectedStore := filepath.Join(xdgData, "pnpm", "store", "pkg")
	if _, _, ok := agentCommitInputs(tctx, agentMutation{Op: api.SourceChangeOpWrite, AbsPath: protectedStore}); ok {
		t.Fatal("protected pnpm/store native write must not enter source history")
	}

	// Missing policy source fails closed uniformly for every outside path.
	confine.SetProtectedObservationPathsSource(nil)
	if _, _, ok := agentCommitInputs(tctx, agentMutation{Op: api.SourceChangeOpWrite, AbsPath: filepath.Join(home, "work-ordinary", "target-a", "note.txt")}); ok {
		t.Fatal("outside native write must fail closed when policy source is unavailable")
	}
}
