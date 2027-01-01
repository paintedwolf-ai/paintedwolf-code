//go:build integration

package integration

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/scan/bundled"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	bundleddriver "github.com/lycaon/lycaon/internal/scan/drivers/bundled"
	scanexecution "github.com/lycaon/lycaon/internal/scan/execution"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/pkg/api"
)

// A scan reads a staged copy of the project. The folder for such copies may be
// reached through a link, as on macOS, and then lies at another depth than its
// name says.
func TestScansOfACopyBehindALinkReportProjectPaths(t *testing.T) {
	testutil.SkipIfShort(t, "runs the real scan engine")
	admissiontest.Enable(t)
	manifest, err := bundled.LoadManifest()
	testutil.FailErr(t, "load scanner manifest", err)
	home, err := configdir.UserConfigDir()
	testutil.FailErr(t, "locate scanner home", err)
	if _, err := bundled.ResolveOpenGrepBinary(manifest, home, configlayout.EngineRoot()); err != nil {
		testutil.MissingScannerResource(t, "opengrep", err)
	}
	scanner := bundleddriver.NewOpenGrepScanner(bundleddriver.OpenGrepOptions{ID: "linked-copy", HomeDir: home, Manifest: manifest, Jobs: 1})

	for name, tc := range map[string]struct{ chosen, compared bool }{
		"whole project":   {},
		"chosen paths":    {chosen: true},
		"base comparison": {chosen: true, compared: true},
	} {
		t.Run(name, func(t *testing.T) {
			store := scan.NewSQLStore(testdbfixture.Open(t, "store.db"))
			coord := newTestCoordinator(t, store, nil)
			project := t.TempDir()
			page := filepath.Join(project, "page.html")
			testutil.FailErr(t, "write base page", os.WriteFile(page, []byte("<script>console.log('ready');</script>\n"), 0o600))
			gittest.InitCommit(t, project, "base")
			base, err := coord.SnapshotStore().EnsurePath(t.Context(), project, sourcesnapshot.VerifyContent)
			testutil.FailErr(t, "capture base", err)
			testutil.FailErr(t, "write page", os.WriteFile(page, []byte("<p>Hi</p>\n<script>const code = location.hash; eval(code);</script>\n"), 0o600))

			folders := t.TempDir()
			physical := filepath.Join(folders, "volume", "deep", "temporary")
			testutil.FailErr(t, "create temporary folder", os.MkdirAll(physical, 0o700))
			link := filepath.Join(folders, "temporary")
			testutil.FailErr(t, "link temporary folder", os.Symlink(physical, link))
			t.Setenv("TMPDIR", link)

			runner := scanexecution.NewRunner(store, &scantest.MockRegistry{Scanner: scanner}, &scan.IngesterImpl{Module: scancfg.DefaultModuleConfig()}, scancfg.DefaultRunnerConfig(), nil)
			runner.Snapshots = coord.SnapshotStore()
			runner.DataDir = filepath.Join(link, "data")
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			runner.OnTerminal = func(context.Context, api.CodeScan) { stop() }

			request := scan.EnqueueRequest{ProjectDir: project, ScannerID: scanner.ID(), Categories: []api.ScanCategory{api.ScanCategorySAST}}
			if tc.chosen {
				request.TargetKind, request.Paths = api.ScanTargetPaths, []string{"page.html"}
			}
			if tc.compared {
				current, err := coord.SnapshotStore().EnsurePath(t.Context(), project, sourcesnapshot.VerifyContent)
				testutil.FailErr(t, "capture current source", err)
				request.SourceSnapshotID, request.BaseSnapshotID = current.ID, base.ID
			}
			created, err := coord.Enqueue(t.Context(), request)
			testutil.FailErr(t, "enqueue scan", err)
			_ = runner.Run(ctx)

			got, err := coord.Get(t.Context(), created.ID)
			testutil.FailErr(t, "read scan", err)
			if got.Status != api.CodeScanStatusComplete || len(got.Warnings) != 0 || len(got.Findings) != 1 {
				t.Fatalf("status %s, error %q, warnings %+v, findings %+v", got.Status, got.Error, got.Warnings, got.Findings)
			}
			if at := got.Findings[0].Locations[0]; at.URI != "page.html" || at.StartLine != 2 {
				t.Errorf("finding at %s:%d", at.URI, at.StartLine)
			}
			if tc.compared && (got.Delta == nil || got.Delta.Counts == nil || got.Delta.Counts.Introduced != 1) {
				t.Errorf("comparison with the base = %+v", got.Delta)
			}
		})
	}
}
