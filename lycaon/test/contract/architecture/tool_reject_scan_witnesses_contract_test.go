package contract

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/scan/access"
	scancadence "github.com/lycaon/lycaon/internal/scan/cadence"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/internal/scan/requests"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/snapshottest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/rejectinventory"
)

func collectScanPathAuthorityWitnesses(t *testing.T) []rejectinventory.Witness {
	t.Helper()
	var witnesses refusalWitnesses
	ctx := t.Context()

	db := testdbfixture.Open(t, "scan-witness.db")
	testdbseed.InsertSession(t, db, "sess", testdbseed.DefaultProjectID)
	store := scanbase.NewSQLStore(db)
	coord := scanbase.NewCoordinator(store, nil, snapshottest.Open(t, store.DB(), t.TempDir()))
	scanners := &scantest.MockRegistry{Scanner: &scantest.MockScanner{IDVal: "sast", CategoryList: []api.ScanCategory{api.ScanCategorySAST}}}
	coord.Registry = scanners
	service := &requests.Rows{
		Database: db, Coordinator: coord, Registry: scanners, Passes: store.FullPasses,
		Full: scancadence.New(store, coord, scanners, nil, scancfg.DefaultGatesConfig(), nil),
	}
	ask := func(tc tools.ToolContext, scope access.CallerScope, path string) error {
		preparer := requests.Preparer{Rows: service, Tool: tc, Scope: func(context.Context, tools.ToolContext) (access.CallerScope, error) { return scope, nil }}
		_, err := preparer.Prepare(ctx, recordcommits.Commit{}, []recordrelations.WriteRequest{{
			Relation: recordrelations.ScanRequests, Op: recordrelations.RequestInsert, ID: "request",
			Values: map[string]any{"categories": `["sast"]`, "paths": `["` + path + `"]`},
		}})
		return err
	}

	root, err := scanbase.CanonicalPath(t.TempDir())
	contractcheck.FailErr(t, "canonical root", err)
	contractcheck.FailErr(t, "write root source", os.WriteFile(filepath.Join(root, "source.go"), []byte("package p\n"), 0o600))

	projectRoots := []projectroot.RootRef{{ID: "r1", Label: "primary", Path: root, IsPrimary: true}}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess", ProjectID: testdbseed.DefaultProjectID},
		Source: tools.InvocationSource{
			ActiveRootID: "r1",
			Roots:        projectRoots,
		},
	}
	witnesses.record(t,
		"scan of a named path in a folder that the call may not read",
		ask(tc, access.CallerScope{}, "source.go"),
		policycode.SandboxReadPathDenied.String(),
		"field github.com/lycaon/lycaon/internal/scan/access.AuthorizedFolder.RootID",
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/scan/requests.resolveTarget", Target: rejectCarrier},
	)

	// Prepare a real isolated worker branch layout for worker branch refusals.
	manager := workspace.NewManager(filepath.Join(t.TempDir(), "branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	binding, layout, err := manager.CreateWorkerBranch(ctx, projectRoots, "r1", "job-1")
	contractcheck.FailErr(t, "create worker branch", err)

	tcBranchNoWorker := tc
	tcBranchNoWorker.Source.Roots = layout.Roots
	tcBranchNoWorker.Source.WorkerBranchRoot = binding.Root
	tcBranchNoWorker.Source.BranchWorkspace = testutil.CompleteBranchWorkspace{}
	witnesses.record(t,
		"scan of a worker's files without the worker's identity",
		ask(tcBranchNoWorker, access.CallerScope{}, "source.go"),
		policycode.SandboxReadPathDenied.String(),
		"github.com/lycaon/lycaon/internal/scan/requests.resolveBranchTarget",
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/scan/requests.branchTarget", Target: rejectCarrier},
	)

	tcWorker := tcBranchNoWorker
	tcWorker.Identity.WorkerJobID = "job-1"
	tcWorker.Identity.WorkerRecordID = "worker-1"
	tcWorker.Identity.ParentSessionID = "parent-sess"
	witnesses.record(t,
		"scan of a worker's folder with no readable file",
		ask(tcWorker, access.CallerScope{
			ProjectID: testdbseed.DefaultProjectID, WorkerID: "worker-1", ParentID: "parent-sess",
			Folders: []access.AuthorizedFolder{{
				RootID: "r1", Incarnation: "inc-1", CanonicalPath: root,
				Inventory: scanfindings.InventoryScope{Readable: func(string) bool { return false }},
			}},
		}, "."),
		policycode.SandboxReadPathDenied.String(),
		"field github.com/lycaon/lycaon/internal/sourcesnapshot.Entry.Path",
		rejectinventory.Source{Function: "(github.com/lycaon/lycaon/internal/scan/requests.folder).workerFiles", Target: rejectCarrier},
	)

	return witnesses
}
