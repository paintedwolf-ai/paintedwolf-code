package integration

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/scan"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A scan request whose scan never runs, because it could not start or because
// its result already exists, still leaves the session owed the end and reports
// that end once the debt is stored.
func TestARequestedScanThatDoesNotRunReportsItsEnd(t *testing.T) {
	for name, request := range map[string]func(t *testing.T, coord *scan.CoordinatorImpl, store *scan.SQLStore, req scan.EnqueueRequest) error{
		"it could not start": func(t *testing.T, coord *scan.CoordinatorImpl, _ *scan.SQLStore, req scan.EnqueueRequest) error {
			req.Paths, req.TargetKind = []string{"src/missing.go"}, api.ScanTargetPaths
			_, err := coord.Enqueue(t.Context(), req)
			if err == nil {
				t.Fatal("a scan of a missing file was admitted")
			}
			return nil
		},
		"its result exists": func(t *testing.T, coord *scan.CoordinatorImpl, store *scan.SQLStore, req scan.EnqueueRequest) error {
			first := req
			first.SessionID = ""
			created, err := coord.Enqueue(t.Context(), first)
			testutil.FailErr(t, "start the first scan", err)
			_, err = store.Runs.MarkComplete(t.Context(), claimScan(t, store, created.ID), &scanoutput.Result{})
			testutil.FailErr(t, "complete the first scan", err)
			_, err = coord.Enqueue(t.Context(), req)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			database := testdbfixture.Open(t, "store.db")
			testdbseed.InsertSession(t, database, "session", testdbseed.DefaultProjectID)
			store := scan.NewSQLStore(database)
			coord := newTestCoordinator(t, store, staticHead{sha: "deadbeef"})
			var reported []string
			coord.OnEnded = func(ctx context.Context, ended api.CodeScan) {
				owed, err := owedresults.SessionsOwedScan(ctx, database, ended.ID)
				testutil.FailErr(t, "read who is owed the scan", err)
				reported = append(reported, owed...)
			}
			err := request(t, coord, store, scan.EnqueueRequest{
				ProjectDir: testProjectDir(t), Categories: []api.ScanCategory{api.ScanCategorySAST},
				ScannerID: "lycaon-sast", Trigger: api.ScanTriggerScanPack, SessionID: "session",
			})
			testutil.FailErr(t, "request the scan", err)
			if len(reported) != 1 || reported[0] != "session" {
				t.Fatalf("the end was reported to %v, want the session once", reported)
			}
		})
	}
}
