package toolapi_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/owedresults"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancadence "github.com/lycaon/lycaon/internal/scan/cadence"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	scantoolapi "github.com/lycaon/lycaon/internal/scan/toolapi"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// Every scan tool names the scans whose end its result states, and no scan that
// still runs.
func TestEveryScanToolNamesTheEndsItShows(t *testing.T) {
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "session", testdbseed.DefaultProjectID)
	dir := t.TempDir()
	store := scanbase.NewSQLStore(database)
	coord := newTestCoordinator(t, store, staticHead{sha: "abc"})
	scanners := &fanOutMockRegistry{scanners: []scanbase.CodeScanner{&scantest.MockScanner{IDVal: "lycaon-sast"}}}
	cadence := scancadence.New(store, coord, scanners, nil, scancfg.DefaultGatesConfig(), nil)
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register", scantoolapi.RegisterScanTools(reg, coord,
		scantoolapi.ResultViews{Reads: store.Reads, FullPasses: store.FullPasses, ResolveScope: attachedPackScope}, scanners, cadence, nil, nil, nil))

	packArgs := map[string]any{"categories": []any{"security"}, "paths": []any{"main.go"}}
	run := func(tool string, args map[string]any) (string, *tools.ToolInvocationOut, error) {
		tctx := scanToolContext("session", dir)
		tctx.Effects.Out = &tools.ToolInvocationOut{}
		out, err := reg.Run(t.Context(), tool, args, tctx)
		return out, tctx.Effects.Out, err
	}
	write := func(source string) {
		testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(dir, "main.go"), []byte(source), 0o600))
	}
	pack := func() string {
		raw, _, err := run("scan_pack", packArgs)
		testutil.FailErr(t, "start a scan", err)
		var result scantoolapi.ScanPackToolResult
		testutil.FailErr(t, "decode the pack", json.Unmarshal([]byte(raw), &result))
		if len(result.ScanIDs) != 1 {
			t.Fatalf("the pack started %v, want one scan", result.ScanIDs)
		}
		return result.ScanIDs[0]
	}
	finish := func(id string) {
		_, err := store.Runs.MarkComplete(t.Context(), claimScan(t, store, id), &scanoutput.Result{})
		testutil.FailErr(t, "finish the scan", err)
	}
	// Only scans of the whole project compare.
	whole := func(delegation string) string {
		created, err := coord.Enqueue(t.Context(), scanbase.EnqueueRequest{
			ProjectDir: dir, Categories: []api.ScanCategory{api.ScanCategorySecurity}, DelegationID: delegation,
		})
		testutil.FailErr(t, "start a scan of the project", err)
		return created.ID
	}
	write("package main\n")
	earlier := whole("earlier")
	finish(earlier)
	write("package main\n\nconst changed = true\n")
	scan, later := pack(), whole("later")
	calls := map[string]struct {
		args  map[string]any
		reads string
	}{
		"scan_pack":    {packArgs, scan},
		"scan_list":    {map[string]any{}, scan},
		"scan_summary": {map[string]any{"scan_ids": []any{scan}}, scan},
		"scan_query":   {map[string]any{"scan_ids": []any{scan}}, scan},
		"scan_compare": {map[string]any{"old_scan_id": earlier, "new_scan_id": later}, later},
	}
	for _, ended := range []bool{false, true} {
		if ended {
			// The catalog has the scans of the pack's scanner claimed last.
			finish(later)
			finish(scan)
		}
		for _, tool := range reg.List() {
			call, known := calls[tool.Name]
			if !known {
				t.Errorf("no call reads a scan with %s", tool.Name)
				continue
			}
			_, out, err := run(tool.Name, call.args)
			if ended {
				testutil.FailErr(t, tool.Name, err)
			}
			if named := slices.ContainsFunc(out.ShownEnds, func(end api.ShownEnd) bool {
				return end.Kind == string(owedresults.KindScan) && end.SourceID == call.reads
			}); named != ended {
				t.Errorf("%s names the end of the scan: %t, ended: %t", tool.Name, named, ended)
			}
		}
	}
	// A cut list can lose the scan's id; a value of its own stays.
	for view, lasts := range map[string]bool{"findings": true, "groups": false, "coverage": false} {
		_, out, err := run("scan_query", map[string]any{"scan_ids": []any{scan}, "view": view})
		testutil.FailErr(t, "query the "+view, err)
		if len(out.ShownEnds) != 1 || len(owedresults.StillShown(out.ShownEnds, api.ResultCut)) == 1 != lasts {
			t.Errorf("the %s view shows %+v, lasting: %t", view, out.ShownEnds, lasts)
		}
	}
}
