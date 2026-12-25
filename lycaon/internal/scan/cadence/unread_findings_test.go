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

// A finding stays, and says why it was not checked, while its file can't be
// read. It goes when the file is seen to be gone or clean, whatever scans ran
// in between.
func TestFindingOfAnUnreadableFileStaysUntilTheFileIsSeenAgain(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	const leak = "dir/leak.txt"
	for _, locked := range []string{leak, "dir"} {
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
					scan := func(changed ...string) api.CodeScan {
						testutil.FailErr(t, "note change", noteCadenceWrites(t.Context(), cadence, root, changed))
						clock.Advance(time.Minute)
						cadence.Tick(t.Context())
						return nextEnded(t, ended)
					}
					scanAll := func() api.CodeScan {
						_, err := cadence.RequestFull(t.Context(), root, nil, api.ScanTriggerManual, scanbase.FullScanContext{})
						testutil.FailErr(t, "request full scan", err)
						return nextEnded(t, ended)
					}
					write(leak, "leak\n")
					write("open.txt", "one\n")
					scanAll()
					requireLeak(t, store, root, true, "")

					target := filepath.Join(root, locked)
					info, err := os.Stat(target)
					testutil.FailErr(t, "stat target", err)
					testutil.FailErr(t, "lock target", os.Chmod(target, 0))
					t.Cleanup(func() { _ = os.Chmod(target, info.Mode()) })
					write("open.txt", "two\n")
					hidden := scan(locked, "open.txt")
					if full {
						hidden = scanAll()
					}
					requireLeak(t, store, root, true, locked)
					if len(hidden.Findings) != 1 || hidden.Findings[0].Unread == nil || hidden.Findings[0].Unread.Path != locked {
						t.Fatalf("scan around %s holds %+v, want its finding marked", locked, hidden.Findings)
					}

					testutil.FailErr(t, "unlock target", os.Chmod(target, info.Mode()))
					testutil.FailErr(t, end, tc.do(filepath.Join(root, leak)))
					scan(leak)
					requireLeak(t, store, root, tc.open, "")
				})
			}
		}
	}
}

func TestFindingStaysWhileFolderGitignoreIsUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	clock := newTestClock()
	cadence, store := newTestCadence(t, clock)
	cadence.Registry.(*scantest.MockRegistry).Scanners = []scanbase.CodeScanner{&leakScanner{}}
	ended := runScans(t, cadence, store)
	root := ledgerRoot(t)
	testutil.FailErr(t, "make folder", os.Mkdir(filepath.Join(root, "dir"), 0o700))
	write := func(rel, body string) {
		testutil.FailErr(t, "write "+rel, os.WriteFile(filepath.Join(root, rel), []byte(body), 0o600))
	}
	scan := func(changed ...string) api.CodeScan {
		testutil.FailErr(t, "note change", noteCadenceWrites(t.Context(), cadence, root, changed))
		clock.Advance(time.Minute)
		cadence.Tick(t.Context())
		return nextEnded(t, ended)
	}
	write("dir/leak.txt", "leak\n")
	write("dir/.gitignore", "*.tmp\n")
	write("open.txt", "one\n")
	_, err := cadence.RequestFull(t.Context(), root, nil, api.ScanTriggerManual, scanbase.FullScanContext{})
	testutil.FailErr(t, "request full scan", err)
	nextEnded(t, ended)
	requireLeak(t, store, root, true, "")

	ignoreFile := filepath.Join(root, "dir", ".gitignore")
	testutil.FailErr(t, "lock .gitignore", os.Chmod(ignoreFile, 0))
	t.Cleanup(func() { _ = os.Chmod(ignoreFile, 0o600) })

	write("open.txt", "two\n")
	hidden := scan("dir/.gitignore", "open.txt")
	requireLeak(t, store, root, true, "dir")
	if len(hidden.Findings) != 1 || hidden.Findings[0].Unread == nil || hidden.Findings[0].Unread.Path != "dir" {
		t.Fatalf("scan with unreadable dir/.gitignore holds %+v, want its finding marked at dir", hidden.Findings)
	}

	testutil.FailErr(t, "unlock .gitignore", os.Chmod(ignoreFile, 0o600))
	write("dir/leak.txt", "clean\n")
	scan("dir/.gitignore", "dir/leak.txt")
	requireLeak(t, store, root, false, "")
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

func requireLeak(t *testing.T, store *scanbase.SQLStore, root string, open bool, unread string) {
	t.Helper()
	page, err := store.Ignores.FindingLedger(t.Context(), root, api.FindingLedgerQueryRequest{Limit: 10})
	testutil.FailErr(t, "read ledger", err)
	if len(page.Entries) != 1 {
		t.Fatalf("ledger = %+v, want one finding", page.Entries)
	}
	entry := page.Entries[0]
	left := ""
	if entry.Finding.Unread != nil {
		left = entry.Finding.Unread.Path
	}
	if entry.State.IsPresent() != open || left != unread {
		t.Fatalf("finding is %s, left out at %q; want open %t, left out at %q", entry.State, left, open, unread)
	}
}
