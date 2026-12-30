package toolapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancadence "github.com/lycaon/lycaon/internal/scan/cadence"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	scantoolapi "github.com/lycaon/lycaon/internal/scan/toolapi"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type folderScanners struct {
	fanOutMockRegistry
	selected map[string][]scanbase.ScannerMeta
}

func (s *folderScanners) SelectForProject(_ context.Context, dir string, categories ...api.ScanCategory) scanbase.Selection {
	return scanbase.ReadSelection(s.selected[dir]).ForCategories(categories)
}

func TestScanPackBindsTargetsBeforeEnqueue(t *testing.T) {
	t.Run("refused pack creates nothing", func(t *testing.T) { exerciseScanPackPaths(t, false) })
	t.Run("each engine gets its own folder", func(t *testing.T) { exerciseScanPackPaths(t, true) })
}

func exerciseScanPackPaths(t *testing.T, accepted bool) {
	ctx := t.Context()
	db := testdbfixture.Open(t, "pack.db")
	testdbseed.InsertSession(t, db, "sess", testdbseed.DefaultProjectID)
	store := scanbase.NewSQLStore(db)
	coord := newTestCoordinator(t, store, nil)
	reg := tools.NewDefaultRegistry()
	scanners := &folderScanners{selected: make(map[string][]scanbase.ScannerMeta)}
	for _, id := range []string{"first", "second", "shared"} {
		scanners.scanners = append(scanners.scanners, &scantest.MockScanner{IDVal: id, CategoryList: []api.ScanCategory{api.ScanCategorySAST}})
	}
	all, err := scanners.List()
	testutil.FailErr(t, "list scanners", err)
	a, err := scanbase.CanonicalPath(t.TempDir())
	testutil.FailErr(t, "first folder", err)
	b, err := scanbase.CanonicalPath(t.TempDir())
	testutil.FailErr(t, "second folder", err)
	scanners.selected[a] = all[:1]
	scanners.selected[b] = all[1:]
	tc := scanToolContext("sess", a)
	tc.Source.Roots = append(tc.Source.Roots, projectroot.RootRef{ID: "r2", Label: "other", Path: b})
	var scope scantoolapi.CallerScope
	for _, root := range tc.Source.Roots {
		testutil.FailErr(t, "write distinct bytes", os.WriteFile(filepath.Join(root.Path, "file.go"), []byte(root.ID), 0o600))
		scope.Folders = append(scope.Folders, scantoolapi.AuthorizedFolder{RootID: root.ID, CanonicalPath: root.Path})
	}
	views := scantoolapi.ResultViews{Reads: store.Reads, FullPasses: store.FullPasses, ResolveScope: func(context.Context, tools.ToolContext) (scantoolapi.CallerScope, error) {
		return scope, nil
	}}
	full := scancadence.New(store, coord, scanners, nil, scancfg.DefaultGatesConfig(), nil)
	testutil.FailErr(t, "register", scantoolapi.RegisterScanTools(reg, coord, views, scanners, full, nil, nil, nil))
	run := func(paths any) (string, error) {
		return reg.Run(ctx, "scan_pack", map[string]any{"paths": paths, "categories": []any{"sast"}}, tc)
	}
	both := []any{"file.go", "@other/file.go"}
	if !accepted {
		reject := func(paths any, invalid bool) {
			t.Helper()
			_, err := run(paths)
			var r *toolrejection.ToolReject
			if err == nil || invalid && (!errors.As(err, &r) || r.Code != policycode.ToolArgsInvalid) {
				t.Errorf("paths %#v rejection = %v", paths, err)
			}
			rows, err := coord.ListBySessionID(ctx, "sess")
			testutil.FailErr(t, "read scans", err)
			if len(rows) != 0 {
				t.Fatalf("refused paths %#v left %d scans", paths, len(rows))
			}
		}
		for _, paths := range []any{nil, []any{}, "file.go", []any{""}, []any{"file.go", 7}} {
			reject(paths, true)
		}
		reject([]any{"file.go", "@other/file.go "}, false)
		reject([]any{"file.go", "@other/missing.go"}, false)
		scope.Folders = scope.Folders[:1]
		reject(both, false)
		scope.Folders = scope.Folders[:2]
		scope.Folders[1].Inventory.Readable = func(string) bool { return false }
		reject(both, false)
		scope.Folders[1].Inventory.Readable = nil
		delete(scanners.selected, b)
		reject(both, false)
		return
	}
	for _, paths := range [][]any{both, {"file.go", filepath.Join(b, "file.go"), "@root/file.go"}} {
		raw, err := run(paths)
		testutil.FailErr(t, "scan named paths", err)
		var pack scantoolapi.ScanPackToolResult
		testutil.FailErr(t, "decode receipt", json.Unmarshal([]byte(raw), &pack))
		expected := map[string]string{"first": "r1", "second": "r2", "shared": "r2"}
		if len(pack.PerScan) != len(expected) || len(pack.ScanIDs) != len(expected) {
			t.Fatalf("paths %#v returned %+v", paths, pack)
		}
		for _, row := range pack.PerScan {
			rec, err := coord.Get(ctx, row.ScanID)
			testutil.FailErr(t, "read scan", err)
			if rec == nil || row.RootID == "" || expected[rec.ScannerID] != row.RootID || rec.TargetKind != api.ScanTargetPaths {
				t.Fatalf("receipt row %+v disagrees with scan %+v", row, rec)
			}
			delete(expected, rec.ScannerID)
			files, err := coord.SnapshotStore().EntriesUnder(ctx, rec.SourceSnapshotID, rec.CanonicalPath, ".")
			testutil.FailErr(t, "read captured files", err)
			if len(files) != 1 || files[0].Path != "file.go" {
				t.Fatalf("wrong captured folder for %+v: %+v", row, files)
			}
			data, err := coord.SnapshotStore().Bytes(ctx, files[0])
			testutil.FailErr(t, "read scan input", err)
			if string(data) != row.RootID {
				t.Fatalf("receipt named %q, captured %q", row.RootID, data)
			}
		}
	}
}

func attachedPackScope(_ context.Context, tc tools.ToolContext) (scantoolapi.CallerScope, error) {
	var scope scantoolapi.CallerScope
	for _, root := range tc.Source.Roots {
		path, err := scanbase.CanonicalPath(root.Path)
		if err != nil {
			return scantoolapi.CallerScope{}, err
		}
		scope.Folders = append(scope.Folders, scantoolapi.AuthorizedFolder{RootID: root.ID, CanonicalPath: path})
	}
	return scope, nil
}

func TestScanPackCannotEnqueueNamedPathsWithoutScope(t *testing.T) {
	reg, coordinator, store, root := registerNativeScanTools(t)
	testdbseed.InsertSession(t, store.DB(), "sess", testdbseed.DefaultProjectID)
	testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(root, "source.go"), []byte("source"), 0o600))
	_, err := reg.Run(t.Context(), "scan_pack", map[string]any{"paths": []any{"source.go"}}, scanToolContext("sess", root))
	var refused *toolrejection.ToolReject
	if !errors.As(err, &refused) || refused.Code != policycode.SandboxReadPathDenied {
		t.Fatalf("missing resolver returned %v", err)
	}
	rows, err := coordinator.ListBySessionID(t.Context(), "sess")
	testutil.FailErr(t, "list created scans", err)
	if len(rows) != 0 {
		t.Fatalf("missing resolver created %d scans", len(rows))
	}
}
