package cadence

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A scan that ended with a named gap has read its files: the next burst holds
// only its own changes. Only a scan that failed leaves its files owed.
func TestNextBurstAfterAScanWithAGap(t *testing.T) {
	gap := &scanoutput.Result{Warnings: []api.ScanWarning{{Kind: api.ScanWarningTargetUnscanned, File: "first.go", Message: "unreadable"}}}
	for name, tc := range map[string]struct {
		result   *scanoutput.Result
		coverage api.ScanCoverageStatus
		next     []string
	}{
		"complete":   {&scanoutput.Result{}, api.ScanCoverageComplete, []string{"second.go"}},
		"with a gap": {gap, api.ScanCoveragePartial, []string{"second.go"}},
		"failed":     {nil, "", []string{"first.go", "second.go"}},
	} {
		t.Run(name, func(t *testing.T) {
			clock := newTestClock()
			cadence, store := newTestCadence(t, clock)
			dir := t.TempDir()
			seedSizedProject(t, dir, 40)
			canonical, err := scanbase.CanonicalPath(dir)
			testutil.FailErr(t, "CanonicalPath", err)
			testutil.FailErr(t, "BaselineRoot", cadence.BaselineRoot(t.Context(), dir))
			completeCadenceScans(t, cadence, store)

			burst := func(file string) {
				testutil.FailErr(t, "write "+file, os.WriteFile(filepath.Join(dir, file), []byte("package p\n"), 0o600))
				testutil.FailErr(t, "note "+file, noteCadenceWrites(t.Context(), cadence, dir, []string{file}))
				clock.Advance(time.Minute)
				cadence.Tick(t.Context())
			}
			burst("first.go")
			for {
				claimed, err := store.Runs.ClaimNext(t.Context())
				if errors.Is(err, scanbase.ErrNoPendingScans) {
					break
				}
				testutil.FailErr(t, "claim scan", err)
				if !slices.Equal(claimed.TargetPaths, []string{"first.go"}) {
					t.Fatalf("first burst = %v", claimed.TargetPaths)
				}
				var won bool
				if tc.result == nil {
					won, err = store.Runs.FinalizeFailure(t.Context(), claimed, api.CodeScanStatusFailed, scanbase.FailureEngine, "stopped")
				} else {
					won, err = store.Runs.MarkComplete(t.Context(), claimed, tc.result)
				}
				testutil.FailErr(t, "end scan", err)
				ended, err := store.Reads.Get(t.Context(), claimed.ID)
				testutil.FailErr(t, "read ended scan", err)
				if !won || (tc.result != nil && ended.CoverageStatus != tc.coverage) {
					t.Fatalf("ended scan = %+v, want %q coverage", ended, tc.coverage)
				}
				cadence.OnTerminal(t.Context(), *ended)
			}

			burst("second.go")
			open, err := store.Reads.OpenScansForPath(t.Context(), canonical)
			testutil.FailErr(t, "read open scans", err)
			if len(open) != 3 {
				t.Fatalf("second burst = %+v, want one scan for each scanner", open)
			}
			for _, scan := range open {
				if got := slices.Sorted(slices.Values(scan.TargetPaths)); !slices.Equal(got, tc.next) {
					t.Errorf("%s reads %v next, want %v", scan.ScannerID, got, tc.next)
				}
			}
		})
	}
}
