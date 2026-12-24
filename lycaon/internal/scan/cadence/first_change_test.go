package cadence

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// An agent's change between attaching a folder and its first baseline is part of
// that baseline, so no comparison names it. It is scanned whatever happens first.
func TestChangeBeforeTheFirstBaselineIsScanned(t *testing.T) {
	type journey struct {
		cadence   *Service
		store     *scanbase.SQLStore
		clock     *testClock
		dir       string
		canonical string
	}
	end := func(status api.CodeScanStatus, code string) func(*testing.T, *journey) {
		return func(t *testing.T, j *journey) {
			ended := endOpenScansFor(t, j.store, status, code)
			if len(ended) == 0 {
				t.Fatal("no scan was running")
			}
			for _, scan := range ended {
				j.cadence.OnTerminal(t.Context(), scan)
			}
		}
	}
	tick := func(t *testing.T, j *journey) {
		j.clock.Advance(time.Minute)
		j.cadence.Tick(t.Context())
	}
	note := func(paths ...string) func(*testing.T, *journey) {
		return func(t *testing.T, j *journey) {
			for _, path := range paths {
				testutil.FailErr(t, "write change", os.WriteFile(filepath.Join(j.dir, path), []byte("package main\n"), 0o600))
			}
			testutil.FailErr(t, "note change", noteCadenceWrites(t.Context(), j.cadence, j.dir, paths))
		}
	}
	restart := func(t *testing.T, j *journey) { j.cadence, j.store = restartCadence(t, j.cadence, j.store) }
	wholeTree := func(t *testing.T, j *journey) {
		testutil.FailErr(t, "note the whole tree", noteCadenceWrites(t.Context(), j.cadence, j.dir, []string{"."}))
	}
	many := make([]string, 60)
	for i := range many {
		many[i] = fmt.Sprintf("file%02d.go", i)
	}
	for name, tc := range map[string]struct {
		steps []func(*testing.T, *journey)
		want  []string
	}{
		"at once":                {steps: []func(*testing.T, *journey){note("main.go"), tick}, want: []string{"main.go"}},
		"after a restart":        {steps: []func(*testing.T, *journey){note("main.go"), restart}, want: []string{"main.go"}},
		"with the whole tree":    {steps: []func(*testing.T, *journey){note("main.go"), wholeTree, tick}, want: []string{"main.go"}},
		"as most of the project": {steps: []func(*testing.T, *journey){note(many...), tick}, want: many},
		"after an interruption":  {steps: []func(*testing.T, *journey){note("main.go"), tick, end(api.CodeScanStatusCanceled, scanbase.FailureInterrupted), restart, tick}, want: []string{"main.go"}},
		"with the change after a failure": {steps: []func(*testing.T, *journey){note("main.go"), tick, end(api.CodeScanStatusFailed, scanbase.FailureEngine), restart, note("next.go"), tick},
			want: []string{"main.go", "next.go"}},
	} {
		t.Run(name, func(t *testing.T) {
			clock := newTestClock()
			cadence, store := newTestCadence(t, clock)
			j := &journey{cadence: cadence, store: store, clock: clock, dir: t.TempDir()}
			var err error
			j.canonical, err = scanbase.CanonicalPath(j.dir)
			testutil.FailErr(t, "canonical root", err)
			for _, step := range tc.steps {
				step(t, j)
			}
			scans, err := j.store.Reads.OpenScansForPath(t.Context(), j.canonical)
			testutil.FailErr(t, "read scans", err)
			for _, scan := range scans {
				if scan.TargetKind != api.ScanTargetPaths || !slices.Equal(scan.TargetPaths, tc.want) {
					t.Fatalf("%s scans %v, want %v", scan.ScannerID, scan.TargetPaths, tc.want)
				}
			}
			if len(scans) != len(defaultTestRegistry().Scanners) {
				t.Fatalf("%d scans run, want one of every scanner", len(scans))
			}
			end(api.CodeScanStatusComplete, "")(t, j)
			requireSeriesBased(t, j.cadence, j.dir)
		})
	}

	// A scan that failed is not repeated by itself.
	t.Run("not again after a failure", func(t *testing.T) {
		clock := newTestClock()
		cadence, store := newTestCadence(t, clock)
		j := &journey{cadence: cadence, store: store, clock: clock, dir: t.TempDir()}
		for _, step := range []func(*testing.T, *journey){note("main.go"), tick, end(api.CodeScanStatusFailed, scanbase.FailureEngine), tick, restart, tick} {
			step(t, j)
		}
		canonical, err := scanbase.CanonicalPath(j.dir)
		testutil.FailErr(t, "canonical root", err)
		requireScannedBy(t, j.store, canonical, "main.go", []string{"lycaon-sast", "lycaon-sca", "lycaon-secrets"})
	})
}
