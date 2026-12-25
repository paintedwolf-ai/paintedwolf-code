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
		scantoolapi.ResultViews{Reads: store.Reads, FullPasses: store.FullPasses}, scanners, cadence, nil, nil, nil))

	packArgs := map[string]any{"categories": []any{"security"}, "paths": []any{"main.go"}}
	run := func(tool string, args map[string]any) (string, *tools.ToolInvocationOut, error) {
		tctx := scanToolContext("session", dir)
		tctx.Effects.Out = &tools.ToolInvocationOut{}
		out, err := reg.Run(t.Context(), tool, args, tctx)
		return out, tctx.Effects.Out, err
	}
	start := func(source string) string {
		testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(dir, "main.go"), []byte(source), 0o600))
		raw, _, err := run("scan_pack", packArgs)
		testutil.FailErr(t, "start a scan", err)
		var pack scantoolapi.ScanPackToolResult
		testutil.FailErr(t, "decode the pack", json.Unmarshal([]byte(raw), &pack))
		if len(pack.ScanIDs) != 1 {
			t.Fatalf("the pack started %v, want one scan", pack.ScanIDs)
		}
		return pack.ScanIDs[0]
	}
	finish := func(id string) {
		_, err := store.Runs.MarkComplete(t.Context(), claimScan(t, store, id), &scanoutput.Result{})
		testutil.FailErr(t, "finish the scan", err)
	}
	earlier := start("package main\n")
	finish(earlier)
	scan := start("package main\n\nconst changed = true\n")
	calls := map[string]map[string]any{
		"scan_pack":    packArgs,
		"scan_list":    {},
		"scan_summary": {"scan_ids": []any{scan}},
		"scan_query":   {"scan_ids": []any{scan}},
		"scan_compare": {"old_scan_id": earlier, "new_scan_id": scan},
	}
	end := owedresults.KindScan.End(scan)
	for _, ended := range []bool{false, true} {
		if ended {
			finish(scan)
		}
		for _, tool := range reg.List() {
			args, known := calls[tool.Name]
			if !known {
				t.Errorf("no call reads a scan with %s", tool.Name)
				continue
			}
			_, out, err := run(tool.Name, args)
			if ended {
				testutil.FailErr(t, tool.Name, err)
			}
			if named := slices.Contains(out.RecordDeliveries.Ends, end); named != ended {
				t.Errorf("%s names the end of the scan: %t, ended: %t", tool.Name, named, ended)
			}
		}
	}
}
