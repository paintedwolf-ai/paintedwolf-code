package requests_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/scan/access"
	"github.com/lycaon/lycaon/internal/scan/cadence"
	"github.com/lycaon/lycaon/internal/scan/configuration"
	"github.com/lycaon/lycaon/internal/scan/requests"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/snapshottest"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// folderScanners selects scanners by folder.
type folderScanners struct {
	scantest.MockRegistry
	selected map[string][]scanbase.ScannerMeta
	// override replaces a folder's whole selection.
	override map[string]scanbase.Selection
}

func (s *folderScanners) SelectForProject(_ context.Context, dir string, categories ...api.ScanCategory) scanbase.Selection {
	if selection, ok := s.override[dir]; ok {
		return selection.ForCategories(categories)
	}
	return scanbase.ReadSelection(s.selected[dir]).ForCategories(categories)
}

// bench is a session on two folders. One scanner is selected for the first
// folder and two for the second.
type bench struct {
	db       *db.Store
	coord    *scanbase.CoordinatorImpl
	scanners *folderScanners
	tool     tools.ToolContext
	scope    access.CallerScope
}

func newBench(t *testing.T) *bench {
	t.Helper()
	b := &bench{db: testdbfixture.Open(t, "requests.db"), scanners: &folderScanners{selected: map[string][]scanbase.ScannerMeta{}}}
	testdbseed.InsertSession(t, b.db, "sess", testdbseed.DefaultProjectID)
	store := scanbase.NewSQLStore(b.db)
	b.coord = scanbase.NewCoordinator(store, nil, snapshottest.Open(t, b.db, t.TempDir()))
	b.coord.Registry = b.scanners
	for _, id := range []string{"first", "second", "shared"} {
		b.scanners.Scanners = append(b.scanners.Scanners, &scantest.MockScanner{IDVal: id, CategoryList: []api.ScanCategory{api.ScanCategorySAST}})
	}
	all, err := b.scanners.List()
	testutil.FailErr(t, "list scanners", err)
	b.tool = tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "sess", ProjectID: testdbseed.DefaultProjectID}, Source: tools.InvocationSource{ActiveRootID: "r1"}}
	for i, root := range []projectroot.RootRef{{ID: "r1", Label: "root", IsPrimary: true}, {ID: "r2", Label: "other"}} {
		root.Path, err = scanbase.CanonicalPath(t.TempDir())
		testutil.FailErr(t, "folder", err)
		testutil.FailErr(t, "write distinct bytes", os.WriteFile(filepath.Join(root.Path, "file.go"), []byte(root.ID), 0o600))
		b.scanners.selected[root.Path] = [][]scanbase.ScannerMeta{all[:1], all[1:]}[i]
		b.tool.Source.Roots = append(b.tool.Source.Roots, root)
		b.scope.Folders = append(b.scope.Folders, access.AuthorizedFolder{RootID: root.ID, CanonicalPath: root.Path})
	}
	return b
}

// service is the service that one run of the app binds.
func (b *bench) service() *requests.Rows {
	store := scanbase.NewSQLStore(b.db)
	return &requests.Rows{
		Database: b.db, Coordinator: b.coord, Registry: b.scanners, Passes: store.FullPasses,
		Full: cadence.New(store, b.coord, b.scanners, nil, configuration.DefaultGatesConfig(), nil),
	}
}

// commit stores a request as a commit does, without starting it.
func (b *bench) commit(t *testing.T, service *requests.Rows, values map[string]any) (recordcommits.RowResult, error) {
	t.Helper()
	request := recordrelations.WriteRequest{
		Relation: recordrelations.ScanRequests, Op: recordrelations.RequestInsert, ID: "request-" + t.Name(), Values: values,
	}
	commit := recordcommits.Commit{Key: recordcommits.Key{SessionID: "sess"}}
	preparer := requests.Preparer{Rows: service, Tool: b.tool, Scope: func(context.Context, tools.ToolContext) (access.CallerScope, error) { return b.scope, nil }}
	completed, err := preparer.Prepare(t.Context(), commit, []recordrelations.WriteRequest{request})
	if err != nil {
		return recordcommits.RowResult{}, err
	}
	request.Prepared = completed[0]
	tx, err := b.db.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin", err)
	rows, err := service.Apply(t.Context(), tx, commit, []recordrelations.WriteRequest{request})
	testutil.FailErr(t, "apply", err)
	testutil.FailErr(t, "commit", tx.Commit())
	return rows[0], nil
}

func (b *bench) row(t *testing.T, service *requests.Rows) recordrelations.ScanRequestsRow {
	t.Helper()
	var readers recordrelations.Readers
	service.BindReader(&readers, "sess")
	rows, gaps, err := readers.ScanRequests(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read requests", err)
	if len(rows) != 1 || len(gaps) != 0 {
		t.Fatalf("requests %+v, gaps %+v", rows, gaps)
	}
	return rows[0]
}

func (b *bench) column(t *testing.T, query string) []string {
	t.Helper()
	rows, err := b.db.QueryContext(t.Context(), query)
	testutil.FailErr(t, query, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var cell string
		testutil.FailErr(t, "scan", rows.Scan(&cell))
		out = append(out, cell)
	}
	testutil.FailErr(t, "rows", rows.Err())
	return out
}

func list(values ...any) string {
	raw, _ := json.Marshal(values)
	return string(raw)
}

func TestARefusedRequestStoresAndStartsNothing(t *testing.T) {
	type breaks func(*bench)
	none := func(*bench) {}
	for name, c := range map[string]struct {
		paths string
		code  policycode.Code
		given breaks
	}{
		"no path":       {"[]", policycode.ToolArgsInvalid, none},
		"a null":        {"null", policycode.ToolArgsInvalid, none},
		"no list":       {"file.go", policycode.ToolArgsInvalid, none},
		"empty path":    {list(""), policycode.ToolArgsInvalid, none},
		"a number":      {list("file.go", 7), policycode.ToolArgsInvalid, none},
		"inexact path":  {list("file.go", "@other/file.go "), policycode.Code{}, none},
		"missing file":  {list("file.go", "@other/missing.go"), policycode.Code{}, none},
		"closed folder": {list("file.go", "@other/file.go"), policycode.SandboxReadPathDenied, func(b *bench) { b.scope.Folders = b.scope.Folders[:1] }},
		"withheld file": {list("file.go", "@other/file.go"), policycode.SandboxReadPathDenied, func(b *bench) {
			b.scope.Folders[1].Inventory.Readable = func(string) bool { return false }
		}},
		"no scanner": {list("file.go", "@other/file.go"), policycode.ScanPackNoHostEngine, func(b *bench) { delete(b.scanners.selected, b.tool.Source.Roots[1].Path) }},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBench(t)
			c.given(b)
			_, err := b.commit(t, b.service(), map[string]any{"categories": list("sast"), "paths": c.paths})
			code := policycode.Code{}
			if refused := new(recordrelations.RequestRefusedError); errors.As(err, &refused) {
				code = refused.Code
			} else if reject := toolrejection.AsToolReject(err); reject != nil {
				code = reject.Code
			}
			if err == nil || !c.code.IsZero() && code != c.code {
				t.Errorf("refusal %v, want %s", err, c.code)
			}
			if got := b.column(t, "SELECT id FROM scan_requests UNION ALL SELECT id FROM code_scans"); len(got) != 0 {
				t.Errorf("a refused request leaves %v", got)
			}
		})
	}
}

// Each folder is scanned by the scanners selected for it, in the version that it
// had when the request was decided.
func TestNamedPathsAreScannedInTheirOwnFolders(t *testing.T) {
	for _, form := range []string{"labels", "absolute"} {
		t.Run(form, func(t *testing.T) {
			b := newBench(t)
			other := "@other/file.go"
			if form == "absolute" {
				other = filepath.Join(b.tool.Source.Roots[1].Path, "file.go")
			}
			service := b.service()
			row, err := b.commit(t, service, map[string]any{"categories": list("sast"), "paths": list("file.go", other, "@root/file.go")})
			testutil.FailErr(t, "request", err)
			write := func(text func(projectroot.RootRef) string) {
				t.Helper()
				for _, root := range b.tool.Source.Roots {
					testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(root.Path, "file.go"), []byte(text(root)), 0o600))
				}
			}
			write(func(projectroot.RootRef) string { return "later" })
			service.Committed(t.Context(), recordcommits.Commit{}, []recordcommits.RowResult{row})
			// Only the decided version can be read from these bytes.
			write(func(root projectroot.RootRef) string { return root.ID })

			got := b.row(t, service)
			var ids []string
			testutil.FailErr(t, "decode scan_ids", json.Unmarshal([]byte(*got.ScanIds), &ids))
			if *got.State != string(requests.StateStarted) || got.PassId != nil {
				t.Errorf("request reads %+v", got)
			}
			want := map[string]string{"first": "r1", "second": "r2", "shared": "r2"}
			for _, id := range ids {
				scan, err := b.coord.Get(t.Context(), id)
				testutil.FailErr(t, "read scan", err)
				files, err := b.coord.SnapshotStore().EntriesUnder(t.Context(), scan.SourceSnapshotID, scan.CanonicalPath, ".")
				testutil.FailErr(t, "read captured files", err)
				if len(files) != 1 || scan.TargetKind != api.ScanTargetPaths {
					t.Fatalf("scan %+v captured %+v", scan, files)
				}
				data, err := b.coord.SnapshotStore().Bytes(t.Context(), files[0])
				testutil.FailErr(t, "read scan input", err)
				if string(data) != want[scan.ScannerID] {
					t.Errorf("%s reads %q, want %q", scan.ScannerID, data, want[scan.ScannerID])
				}
				delete(want, scan.ScannerID)
			}
			if len(want) != 0 {
				t.Errorf("no scan by %v in %v", want, ids)
			}

			for _, id := range ids {
				_, err := b.db.ExecContext(t.Context(), "UPDATE code_scans SET status = 'failed', error = 'stopped' WHERE id = ?", id)
				testutil.FailErr(t, "end scan", err)
			}
			if got := b.row(t, service); *got.State != "settled" {
				t.Errorf("a request whose scans have ended reads %s", *got.State)
			}
		})
	}
}

// The app can stop between the commit and the start. The next run starts what
// was asked for, and no later run starts it again.
func TestAStoredRequestStartsOnceAfterARestart(t *testing.T) {
	for name, values := range map[string]map[string]any{
		"whole folder": {"categories": list("sast")},
		"named file":   {"categories": list("sast"), "paths": list("file.go")},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBench(t)
			_, err := b.commit(t, b.service(), values)
			testutil.FailErr(t, "request", err)
			const started = "SELECT id FROM security_full_passes UNION ALL SELECT id FROM code_scans ORDER BY 1"
			if got := b.column(t, started); len(got) != 0 {
				t.Fatalf("started %v before the app was told", got)
			}
			next := b.service()
			testutil.FailErr(t, "recover", next.Recover(t.Context()))
			first, row := b.column(t, started), b.row(t, next)
			if len(first) == 0 || *row.State != string(requests.StateStarted) {
				t.Fatalf("recovery started %v, the request reads %+v", first, row)
			}
			last := b.service()
			testutil.FailErr(t, "recover again", last.Recover(t.Context()))
			testutil.FailErr(t, "start again", last.Start(t.Context(), row.RequestId))
			if got := b.column(t, started); !slices.Equal(got, first) {
				t.Errorf("a second recovery turns %v into %v", first, got)
			}
		})
	}
}

// The app can also stop after the pass is stored and before its scanners are
// asked. When none of them can be asked any more, the request ends and says why.
func TestAPassThatNoScannerCanJoinFailsItsRequest(t *testing.T) {
	for name, selection := range map[string]scanbase.Selection{
		"deselected": scanbase.ReadSelection(nil),
		"unreadable": scanbase.UnreadSelection(nil, errors.New("broken selection")),
	} {
		t.Run(name, func(t *testing.T) {
			b := newBench(t)
			row, err := b.commit(t, b.service(), map[string]any{"categories": list("sast")})
			testutil.FailErr(t, "request", err)
			folder := b.tool.Source.Roots[0].Path
			testutil.FailErr(t, "store the pass", scanbase.NewSQLStore(b.db).FullPasses.InsertFullPass(t.Context(), scanbase.FullPassDraft{
				ID: row.RowID, CanonicalPath: folder, Scanners: []string{"first"}, Trigger: api.ScanTriggerScanPack, RequestedAt: time.Now(),
			}))
			b.scanners.override = map[string]scanbase.Selection{folder: selection}
			next := b.service()
			testutil.FailErr(t, "recover", next.Recover(t.Context()))
			if got := b.row(t, next); *got.State != string(requests.StateFailed) || got.Error == nil {
				t.Errorf("request reads %+v", got)
			}
		})
	}
}

// A start that fails in one folder still names the scans that run in another.
func TestAFailedStartNamesTheScansItStarted(t *testing.T) {
	b := newBench(t)
	service := b.service()
	_, err := b.commit(t, service, map[string]any{"categories": list("sast"), "paths": list("file.go", "@other/file.go")})
	testutil.FailErr(t, "request", err)
	delete(b.scanners.selected, b.tool.Source.Roots[1].Path)
	testutil.FailErr(t, "start", service.Recover(t.Context()))
	got, started := b.row(t, service), b.column(t, "SELECT id FROM code_scans")
	if *got.State != string(requests.StateFailed) || len(started) != 1 || *got.ScanIds != list(started[0]) {
		t.Errorf("with scans %v the request reads %+v", started, got)
	}
}

// Nothing is left to wait for, and the reader learns that no result remains.
func TestScansThatAreGoneLeaveAGap(t *testing.T) {
	b := newBench(t)
	service := b.service()
	_, err := b.commit(t, service, map[string]any{"categories": list("sast"), "paths": list("file.go")})
	testutil.FailErr(t, "request", err)
	testutil.FailErr(t, "start", service.Recover(t.Context()))
	ids := b.column(t, "SELECT id FROM code_scans")
	_, err = b.db.ExecContext(t.Context(), "DELETE FROM code_scans")
	testutil.FailErr(t, "delete scans", err)
	var readers recordrelations.Readers
	service.BindReader(&readers, "sess")
	rows, gaps, err := readers.ScanRequests(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read requests", err)
	if len(rows) != 1 || *rows[0].State != "settled" || len(gaps) != 1 || gaps[0].Reason != recordrelations.ReasonNotRetained || gaps[0].Subject != ids[0] {
		t.Errorf("rows %+v, gaps %+v", rows, gaps)
	}
}
