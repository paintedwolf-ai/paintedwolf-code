package cadence

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	scanexecution "github.com/lycaon/lycaon/internal/scan/execution"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/testutil"
	servicetest "github.com/lycaon/lycaon/internal/testutil/scantest"
	"github.com/lycaon/lycaon/pkg/api"
)

// leakScanner reports every file it is given that holds a leak.
type leakScanner struct{ scantest.MockScanner }

func (*leakScanner) Run(_ context.Context, req scanbase.ScanRequest) (*scanoutput.Result, error) {
	result := &scanoutput.Result{Categories: req.Categories}
	err := filepath.WalkDir(req.ProjectDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		body, err := os.ReadFile(path)
		if err != nil || !strings.Contains(string(body), "leak") {
			return err
		}
		rel, err := filepath.Rel(req.ProjectDir, path)
		if err != nil {
			return err
		}
		result.Findings = append(result.Findings, findingstest.Finding("leak", api.FindingLevelHigh, "leak", filepath.ToSlash(rel), 1))
		return nil
	})
	result.FindingsCount = len(result.Findings)
	return result, err
}

// A finding stays while its file can't be read. It goes when the file is seen to be gone or clean, whatever scans ran
// in between.
func TestFindingOfAnUnreadableFileStaysUntilTheFileIsSeenAgain(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	const leak = "dir/leak.txt"
	for _, locked := range []string{leak, "dir", "dir/.gitignore"} {
		for between, full := range map[string]bool{"change": false, "full scan": true} {
			for end, tc := range map[string]struct {
				do   func(string) error
				open bool
			}{
				"deleted":  {os.Remove, false},
				"cleaned":  {func(path string) error { return os.WriteFile(path, []byte("clean\n"), 0o600) }, false},
				"readable": {func(string) error { return nil }, true},
			} {
				t.Run(locked+"/"+between+"/"+end, func(t *testing.T) {
					clock := newTestClock()
					cadence, store := newTestCadence(t, clock)
					cadence.Registry.(*scantest.MockRegistry).Scanners = []scanbase.CodeScanner{&leakScanner{}}
					ended := runScans(t, cadence, store)
					root := ledgerRoot(t)
					testutil.FailErr(t, "make folder", os.Mkdir(filepath.Join(root, "dir"), 0o700))
					write := func(rel, body string) {
						testutil.FailErr(t, "write "+rel, os.WriteFile(filepath.Join(root, rel), []byte(body), 0o600))
					}
					note := func(changed string) {
						testutil.FailErr(t, "note change", noteCadenceWrites(t.Context(), cadence, root, []string{changed}))
						clock.Advance(time.Minute)
						cadence.Tick(t.Context())
					}
					scan := func(changed string) api.CodeScan {
						note(changed)
						return nextEnded(t, ended)
					}
					scanAll := func() api.CodeScan {
						_, err := cadence.RequestFull(t.Context(), root, nil, api.ScanTriggerManual, scanbase.FullScanContext{})
						testutil.FailErr(t, "request full scan", err)
						return nextEnded(t, ended)
					}
					write(leak, "leak\n")
					write("dir/.gitignore", "*.tmp\n")
					write("open.txt", "one\n")
					scanAll()
					requireLeak(t, store, root, true)

					target := filepath.Join(root, locked)
					info, err := os.Stat(target)
					testutil.FailErr(t, "stat target", err)
					testutil.FailErr(t, "lock target", os.Chmod(target, 0))
					t.Cleanup(func() { _ = os.Chmod(target, info.Mode()) })
					note(locked) // The lock alone is not a deletion, so it must leave nothing to scan.
					write("open.txt", "two\n")
					hidden := scan("open.txt")
					if full {
						hidden = scanAll()
					}
					requireLeak(t, store, root, true)
					if len(hidden.Findings) != 1 {
						t.Fatalf("scan around %s holds %+v, want its finding", locked, hidden.Findings)
					}

					testutil.FailErr(t, "unlock target", os.Chmod(target, info.Mode()))
					testutil.FailErr(t, end, tc.do(filepath.Join(root, leak)))
					scan(leak)
					requireLeak(t, store, root, tc.open)
				})
			}
		}
	}
}

// A landed change lists its deletions before its scan's source is captured. What
// the scan finds at a listed path decides, not the list.
func TestListedDeletionFixesAFindingOnlyWhenTheFileIsGone(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	const leak = "dir/leak.txt"
	lock := func(t *testing.T, path string) error {
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		t.Cleanup(func() { _ = os.Chmod(path, info.Mode()) })
		return os.Chmod(path, 0)
	}
	for name, tc := range map[string]struct {
		do   func(t *testing.T, path string) error
		open bool
	}{
		"gone":          {func(_ *testing.T, path string) error { return os.Remove(path) }, false},
		"back clean":    {func(_ *testing.T, path string) error { return os.WriteFile(path, []byte("clean\n"), 0o600) }, false},
		"back":          {func(*testing.T, string) error { return nil }, true},
		"unreadable":    {lock, true},
		"folder locked": {func(t *testing.T, path string) error { return lock(t, filepath.Dir(path)) }, true},
	} {
		t.Run(name, func(t *testing.T) {
			cadence, store := newTestCadence(t, newTestClock())
			cadence.Registry.(*scantest.MockRegistry).Scanners = []scanbase.CodeScanner{&leakScanner{}}
			ended := runScans(t, cadence, store)
			root := ledgerRoot(t)
			path := filepath.Join(root, leak)
			testutil.FailErr(t, "make folder", os.Mkdir(filepath.Dir(path), 0o700))
			testutil.FailErr(t, "write leak", os.WriteFile(path, []byte("leak\n"), 0o600))
			_, err := cadence.RequestFull(t.Context(), root, nil, api.ScanTriggerManual, scanbase.FullScanContext{})
			testutil.FailErr(t, "request full scan", err)
			full := nextEnded(t, ended)
			requireLeak(t, store, root, true)

			testutil.FailErr(t, name, tc.do(t, path))
			testutil.FailErr(t, "note change", noteCadenceWrites(t.Context(), cadence, root, []string{leak}))
			_, err = cadence.Coordinator.Enqueue(t.Context(), scanbase.EnqueueRequest{
				ProjectDir: root, Categories: full.Categories, ScannerID: full.ScannerID,
				DeletedPaths: []string{leak}, Trigger: api.ScanTriggerLandedChange,
				ExecutionManifest: full.ExecutionManifest, ExecutionFingerprint: full.ExecutionFingerprint,
			})
			testutil.FailErr(t, "enqueue landed scan", err)
			landed := nextEnded(t, ended)
			requireLeak(t, store, root, tc.open)
			if (len(landed.Findings) == 1) != tc.open {
				t.Fatalf("landed scan holds %+v, want the finding %t", landed.Findings, tc.open)
			}
		})
	}
}

func runScans(t *testing.T, cadence *Service, store *scanbase.SQLStore) <-chan api.CodeScan {
	t.Helper()
	runner := scanexecution.NewRunner(store, cadence.Registry, &scanbase.IngesterImpl{Module: scancfg.DefaultModuleConfig()}, scancfg.DefaultRunnerConfig(), nil)
	runner.Snapshots = cadence.Coordinator.SnapshotStore()
	ended := make(chan api.CodeScan, 1)
	runner.OnTerminal = func(ctx context.Context, scan api.CodeScan) {
		cadence.OnTerminal(ctx, scan)
		ended <- scan
	}
	servicetest.RunService(t, runner.Run)
	return ended
}

func nextEnded(t *testing.T, ended <-chan api.CodeScan) api.CodeScan {
	t.Helper()
	select {
	case scan := <-ended:
		if scan.Status != api.CodeScanStatusComplete {
			t.Fatalf("scan ended %s: %s", scan.Status, scan.Error)
		}
		return scan
	case <-t.Context().Done():
		t.Fatal("no scan ran")
		return api.CodeScan{}
	}
}

func requireLeak(t *testing.T, store *scanbase.SQLStore, root string, open bool) {
	t.Helper()
	page, err := store.Ignores.FindingLedger(t.Context(), root, api.FindingLedgerQueryRequest{Limit: 10})
	testutil.FailErr(t, "read ledger", err)
	if len(page.Entries) != 1 {
		t.Fatalf("ledger = %+v, want one finding", page.Entries)
	}
	if state := page.Entries[0].State; state.IsPresent() != open {
		t.Fatalf("finding is %s, want open %t", state, open)
	}
}
