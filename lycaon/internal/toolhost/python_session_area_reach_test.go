package toolhost

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonhttp"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

// TestPythonGuestAccessMatchesTurnReachAcrossMountsAndRestrictions exercises
// real production Python guest workspace construction (buildPortablePythonRequest
// + pythondocuments.NewHostDocumentStore.ReadDocument) alongside tools.TurnReach
// across mounted areas, absent mounts, withheld output views, and restricted
// workspace ReadGlobs.
func TestPythonGuestAccessMatchesTurnReachAcrossMountsAndRestrictions(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	workspace := t.TempDir()
	outDir := t.TempDir()
	scratchDir := t.TempDir()

	testutil.FailErr(t, "write workspace allowed", os.WriteFile(filepath.Join(workspace, "allowed.txt"), []byte("workspace-ok"), 0o600))
	testutil.FailErr(t, "write workspace secret", os.WriteFile(filepath.Join(workspace, "secret.txt"), []byte("workspace-denied"), 0o600))
	testutil.FailErr(t, "mkdir output results", os.MkdirAll(filepath.Join(outDir, "results", "job-1"), 0o700))
	testutil.FailErr(t, "write output file", os.WriteFile(filepath.Join(outDir, "results", "job-1", "body.txt"), []byte("output-payload"), 0o444))
	testutil.FailErr(t, "write scratch file", os.WriteFile(filepath.Join(scratchDir, "work.txt"), []byte("scratch-payload"), 0o600))

	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{{
		ID:        "restricted-py",
		Tools:     map[string]bool{"python": true},
		ReadGlobs: []string{"allowed.txt"},
	}})

	baseTC := func(sessionOut, sessionScratch string) tools.ToolContext {
		return tools.ToolContext{
			Identity: tools.InvocationIdentity{
				SessionID: "sess-reach",
				ProjectID: "proj-reach",
				Agent:     "restricted-py",
			},
			Turn: tools.InvocationTurn{
				TurnOfferedToolNames: []string{"python"},
			},
			Source: tools.InvocationSource{
				Roots:        []projectroot.RootRef{{ID: "primary", Label: "repo", Path: workspace}},
				ActiveRootID: "primary",
			},
			Host: tools.InvocationHost{
				SessionOutputDir:  sessionOut,
				SessionScratchDir: sessionScratch,
			},
		}
	}

	readTarget := func(store *pythondocuments.HostDocumentStore, rootID, rel string) (string, pythonruntime.Errno) {
		snap, errno := store.ReadDocument(ctx, pythonruntime.CanonicalTarget{
			RootID:  rootID,
			RelPath: rel,
		})
		return string(snap.Bytes), errno
	}

	// 1. Both @output and @scratch mounted under restricted workspace profile:
	//    - TurnReach reports true/true.
	//    - Guest reads @output and @scratch succeed by construction (buildPythonRoots).
	//    - Workspace ReadGlobs still enforce allowed.txt (success) vs secret.txt (denied).
	t.Run("mounted_both_with_restricted_workspace", func(t *testing.T) {
		tc := baseTC(outDir, scratchDir)
		reach := tools.TurnReach(tc)
		if !reach.CanReadOutputFile() || !reach.CanReadScratchFile() {
			t.Fatalf("TurnReach = (output=%t, scratch=%t), want (true, true)", reach.CanReadOutputFile(), reach.CanReadScratchFile())
		}
		pyReq, layout, _ := buildPortablePythonRequest(ctx, boundary, pythonhttp.HTTPAuthority{}, nil, tc, "python", false)
		if layout.SessionOutputDir == "" {
			t.Fatal("expected an output folder when SessionOutputDir is mounted")
		}
		store := pythondocuments.NewHostDocumentStore(pyReq.Roots, nil, nil)

		if got, errno := readTarget(store, projectroot.VirtualOutputLabel, "results/job-1/body.txt"); errno != pythonruntime.ErrnoSuccess || got != "output-payload" {
			t.Fatalf("@output read failed: errno=%v got=%q", errno, got)
		}
		if got, errno := readTarget(store, projectroot.VirtualScratchLabel, "work.txt"); errno != pythonruntime.ErrnoSuccess || got != "scratch-payload" {
			t.Fatalf("@scratch read failed: errno=%v got=%q", errno, got)
		}
		if got, errno := readTarget(store, "primary", "allowed.txt"); errno != pythonruntime.ErrnoSuccess || got != "workspace-ok" {
			t.Fatalf("workspace allowed.txt read failed: errno=%v got=%q", errno, got)
		}
		if _, errno := readTarget(store, "primary", "secret.txt"); errno == pythonruntime.ErrnoSuccess {
			t.Fatal("expected restricted workspace secret.txt read to be denied")
		}
	})

	// 2. Absent mounts (host directories exist on disk, but omitted from tc.Host):
	//    - TurnReach reports false/false.
	//    - Guest reads against @output and @scratch fail (ENOENT).
	t.Run("absent_mounts_with_host_dirs_present", func(t *testing.T) {
		tc := baseTC("", "")
		reach := tools.TurnReach(tc)
		if reach.CanReadOutputFile() || reach.CanReadScratchFile() {
			t.Fatalf("TurnReach = (output=%t, scratch=%t), want (false, false)", reach.CanReadOutputFile(), reach.CanReadScratchFile())
		}
		pyReq, layout, _ := buildPortablePythonRequest(ctx, boundary, pythonhttp.HTTPAuthority{}, nil, tc, "python", false)
		if layout.SessionOutputDir != "" {
			t.Fatal("expected no output folder when SessionOutputDir is empty")
		}
		store := pythondocuments.NewHostDocumentStore(pyReq.Roots, nil, nil)

		if _, errno := readTarget(store, projectroot.VirtualOutputLabel, "results/job-1/body.txt"); errno != pythonruntime.ErrnoENOENT {
			t.Fatalf("expected ENOENT for unmounted @output, got %v", errno)
		}
		if _, errno := readTarget(store, projectroot.VirtualScratchLabel, "work.txt"); errno != pythonruntime.ErrnoENOENT {
			t.Fatalf("expected ENOENT for unmounted @scratch, got %v", errno)
		}
	})

	// 3. Output-only mounted: @output succeeds, @scratch fails (agrees with TurnReach).
	t.Run("output_only_mounted", func(t *testing.T) {
		tc := baseTC(outDir, "")
		reach := tools.TurnReach(tc)
		if !reach.CanReadOutputFile() || reach.CanReadScratchFile() {
			t.Fatalf("TurnReach = (output=%t, scratch=%t), want (true, false)", reach.CanReadOutputFile(), reach.CanReadScratchFile())
		}
		pyReq, _, _ := buildPortablePythonRequest(ctx, boundary, pythonhttp.HTTPAuthority{}, nil, tc, "python", false)
		store := pythondocuments.NewHostDocumentStore(pyReq.Roots, nil, nil)

		if got, errno := readTarget(store, projectroot.VirtualOutputLabel, "results/job-1/body.txt"); errno != pythonruntime.ErrnoSuccess || got != "output-payload" {
			t.Fatalf("@output read failed: errno=%v got=%q", errno, got)
		}
		if _, errno := readTarget(store, projectroot.VirtualScratchLabel, "work.txt"); errno != pythonruntime.ErrnoENOENT {
			t.Fatalf("expected ENOENT for unmounted @scratch, got %v", errno)
		}
	})

	// 4. Host SessionOutputDir present on disk, but EnsureSessionViews fails:
	//    preparePythonOutputDir withholds the @output mount so guest read fails
	//    with ENOENT even though the host directory exists.
	t.Run("withheld_output_mount_on_view_repair_failure", func(t *testing.T) {
		calls := 0
		tc := baseTC(outDir, scratchDir)
		tc.Host.SessionOutputViews = failingOutputViewRepairer{err: errors.New("view store offline"), calls: &calls}
		pyReq, layout, _ := buildPortablePythonRequest(ctx, boundary, pythonhttp.HTTPAuthority{}, nil, tc, "python", false)
		if layout.SessionOutputDir != "" || calls != 1 {
			t.Fatalf("expected no output folder and 1 repair call, got output %q calls=%d", layout.SessionOutputDir, calls)
		}
		store := pythondocuments.NewHostDocumentStore(pyReq.Roots, nil, nil)

		if _, errno := readTarget(store, projectroot.VirtualOutputLabel, "results/job-1/body.txt"); errno != pythonruntime.ErrnoENOENT {
			t.Fatalf("expected ENOENT for withheld @output mount, got %v", errno)
		}
		if got, errno := readTarget(store, projectroot.VirtualScratchLabel, "work.txt"); errno != pythonruntime.ErrnoSuccess || got != "scratch-payload" {
			t.Fatalf("unaffected @scratch read failed: errno=%v got=%q", errno, got)
		}
	})
}
