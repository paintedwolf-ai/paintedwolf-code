package records_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// The count of a stored scan leaves out what the reader may not see, and the
// answer says that something is withheld.
func TestScanDetailsCountOnlyWhatTheReaderSees(t *testing.T) {
	store := testdbfixture.Open(t, "scan_details.db")
	testdbseed.InsertSession(t, store, "sess-1", testdbseed.DefaultProjectID)
	testdbseed.InsertSession(t, store, "sess-2", testdbseed.DefaultProjectID)
	scans := scanbase.NewSQLStore(store)
	testutil.FailErr(t, "request the scan", scans.Runs.Insert(t.Context(), api.CodeScan{
		ID: "scan-1", SessionID: "sess-1", CanonicalPath: "/repo", ScannerID: "opengrep", SourceSnapshotID: "snap",
		Categories: []api.ScanCategory{api.ScanCategorySecurity}, Status: api.CodeScanStatusPending,
	}, nil, ""))
	claimed, err := scans.Runs.ClaimNext(t.Context())
	testutil.FailErr(t, "claim the scan", err)
	won, err := scans.Runs.MarkComplete(t.Context(), claimed, &scanoutput.Result{FindingsCount: 3, Findings: []api.SecurityFinding{
		findingstest.Finding("r.one", api.FindingLevelHigh, "m", "public/a.go", 1),
		findingstest.Finding("r.two", api.FindingLevelHigh, "m", "public/b.go", 1),
		findingstest.Finding("r.three", api.FindingLevelHigh, "m", "private/key.go", 1),
	}})
	testutil.FailErr(t, "complete the scan", err)
	if !won {
		t.Fatal("the scan did not complete")
	}

	public := func(rel string) bool { return strings.HasPrefix(rel, "public/") }
	withheld := []recordrelations.Incomplete{{Reason: recordrelations.ReasonWithheld, Subject: "scan-1", Count: 1}}
	for name, tc := range map[string]struct {
		session string
		folders []scanfindings.InventoryScope
		rows    int
		count   *int64
		gaps    []recordrelations.Incomplete
	}{
		"every path":              {"sess-1", []scanfindings.InventoryScope{{RootPath: "/repo"}}, 1, new(int64(3)), nil},
		"one folder":              {"sess-1", []scanfindings.InventoryScope{{RootPath: "/repo", Readable: public, Restricted: true}}, 1, new(int64(2)), withheld},
		"not this project folder": {"sess-1", nil, 1, nil, withheld},
		"another session":         {"sess-2", []scanfindings.InventoryScope{{RootPath: "/repo"}}, 0, nil, nil},
	} {
		readers := &recordrelations.Readers{}
		(&scanrecords.Provider{Passes: scans.FullPasses}).BindSession(readers, func(context.Context) (scanrecords.SessionSummaryScope, error) {
			return scanrecords.SessionSummaryScope{ProjectID: testdbseed.DefaultProjectID, SessionID: tc.session, Authorized: true, Folders: tc.folders}, nil
		})
		rows, gaps, err := readers.ScanDetails(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, name, err)
		if len(rows) != tc.rows || !slices.Equal(gaps, tc.gaps) {
			t.Errorf("%s: rows %+v, gaps %+v, want %d rows and %+v", name, rows, gaps, tc.rows, tc.gaps)
			continue
		}
		if tc.rows == 1 && (rows[0].FindingCount == nil) != (tc.count == nil) || tc.count != nil && *rows[0].FindingCount != *tc.count {
			t.Errorf("%s: finding count %v, want %v", name, rows[0].FindingCount, tc.count)
		}
	}
}
