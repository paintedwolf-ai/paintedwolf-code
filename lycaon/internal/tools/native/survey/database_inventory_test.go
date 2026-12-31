package survey

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
)

type scanAttemptRecord struct {
	attempt     int
	startVisits int
	disk        []string
	editorStart int
	editor      []string
	openDisk    int
	discarded   bool
	committed   bool
}

type scanAttemptTracker struct {
	docs     *databaseDrafts
	attempts []*scanAttemptRecord
	active   *scanAttemptRecord
}

func attachScanTracker(v *DatabaseView, docs *databaseDrafts, onCapture func(attempt int, path string)) *scanAttemptTracker {
	tr := &scanAttemptTracker{docs: docs}
	baseCapture := v.Capture
	v.Capture = func(ctx context.Context, path string) (sourceview.InventoryCapture, error) {
		if tr.active != nil && docs.visits >= tr.active.startVisits+2 {
			// A new scanOnce called pinGeneration after the previous attempt's verifyRead.
			tr.active.editor = append([]string(nil), docs.opened[tr.active.editorStart:]...)
			tr.active.discarded = true
			tr.active = nil
		}
		if tr.active == nil {
			rec := &scanAttemptRecord{attempt: len(tr.attempts), startVisits: docs.visits, editorStart: len(docs.opened)}
			tr.attempts = append(tr.attempts, rec)
			tr.active = rec
		}
		rec := tr.active
		rec.disk = append(rec.disk, filepath.Base(path))
		captured, err := baseCapture(ctx, path)
		if err != nil {
			return sourceview.InventoryCapture{}, err
		}
		rec.editor = append([]string(nil), docs.opened[rec.editorStart:]...)
		rec.openDisk++
		var once sync.Once
		origClose := captured.Close
		captured.Close = func() {
			once.Do(func() {
				rec.openDisk--
				if origClose != nil {
					origClose()
				}
			})
		}
		if onCapture != nil {
			onCapture(rec.attempt, path)
		}
		return captured, nil
	}
	return tr
}

func (tr *scanAttemptTracker) finalizeUncommitted() {
	if tr.active != nil {
		tr.active.editor = append([]string(nil), tr.docs.opened[tr.active.editorStart:]...)
		tr.active = nil
	}
}

func TestDatabaseInventoryScopeAcrossOrigins(t *testing.T) {
	for _, state := range []string{"unwatched", "outdated", "indexed"} {
		t.Run(state, func(t *testing.T) {
			root := t.TempDir()
			ctx := t.Context()
			write := func(path, text string) {
				t.Helper()
				full := filepath.Join(root, path)
				testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(full), 0700))
				testutil.FailErr(t, "write", os.WriteFile(full, []byte(text), 0600))
			}
			write(".gitignore", "ignored/\n")
			write("pkg/.gitignore", "local*.py\n")
			for _, name := range []string{"pkg/dirty.py", "ignored/hidden.py", "pkg/private/hidden.py", "pkg/local.py", "pkg/off.py", "pkg/.secret.py"} {
				write(name, "disk")
			}
			tc := testfixture.Context(root)
			tc.Identity.ProjectID = "p"
			docs := &databaseDrafts{drafts: map[string]tools.EditorDocumentText{}}
			tc.Source.EditorDocuments = docs
			for _, name := range []string{"pkg/dirty.py", "pkg/new.py", "ignored/new.py", "pkg/local-new.py", "pkg/private/new.py", "pkg/.secret.py"} {
				docs.drafts[name] = tools.EditorDocumentText{ID: name, Path: name, RootID: "r1", Revision: 2, Text: "draft", Dirty: true, Absent: name != "pkg/dirty.py" && name != "pkg/.secret.py"}
			}
			v, _, _ := scopedSource(t, root, tc)
			defer v.Close()
			catalog := sourcecatalog.New()
			v.Catalog = catalog
			roots := []sourcecatalog.Root{{ID: v.Root.ID, Path: root}}
			if state == "outdated" {
				write("removed.py", "obsolete")
				_, _, err := catalog.ObserveWithin(ctx, "p", roots, time.Minute)
				testutil.FailErr(t, "prior snapshot", err)
				testutil.FailErr(t, "remove obsolete", os.Remove(filepath.Join(root, "removed.py")))
			}
			write("pkg/current.py", "current")
			if state == "indexed" {
				repochangetest.Watch(t, root)
				_, _, err := catalog.ObserveWithin(ctx, "p", roots, time.Minute)
				testutil.FailErr(t, "indexed snapshot", err)
			}
			v.Scope.Filter = func(path string, dir bool) bool {
				if dir {
					return path != "pkg/private"
				}
				return path != "pkg/off.py"
			}
			v.ensureScope()
			// A selected path can arrive without an earlier full walk.
			// Excluded parents must prevent both editor opens and disk
			// captures, even when the filename itself passes the filter.
			var excludedDisk []string
			baseCapture := v.Capture
			excludedCapture := func(ctx context.Context, path string) (sourceview.InventoryCapture, error) {
				excludedDisk = append(excludedDisk, filepath.Base(path))
				return baseCapture(ctx, path)
			}
			for _, denied := range []string{"pkg/private/hidden.py", "pkg/private/new.py", "pkg/off.py"} {
				probe, _, _ := scopedSource(t, root, tc)
				probe.Scope.Filter, probe.Catalog, probe.Capture = v.Scope.Filter, catalog, excludedCapture
				selected, err := probe.FilesAt(ctx, graph.ReadsPath, denied)
				probe.Close()
				if !errors.Is(err, graph.ErrInventoryPartial) || len(selected) != 0 || len(excludedDisk) != 0 || len(docs.opened) != 0 {
					t.Fatalf("excluded selection %s reached a source owner: files=%v err=%v disk=%v editor=%v", denied, selected, err, excludedDisk, docs.opened)
				}
			}
			tr := attachScanTracker(v, docs, nil)
			var attemptsAfterPin, editorAfterPin int
			for iter := range 2 {
				files, err := v.Files(ctx, graph.ReadsPath)
				testutil.FailErr(t, "authorized inventory", err)
				var paths []string
				for _, f := range files {
					paths = append(paths, f.Path)
					text, err := v.Read(ctx, f)
					testutil.FailErr(t, "pin", err)
					want := "draft"
					if f.Path == "pkg/current.py" {
						want = "current"
					}
					if string(text) != want {
						t.Fatalf("wrong origin %s=%q", f.Path, text)
					}
				}
				slices.Sort(paths)
				if !slices.Equal(paths, []string{"pkg/current.py", "pkg/dirty.py", "pkg/new.py"}) {
					t.Fatalf("paths=%v", paths)
				}
				if iter == 0 {
					if len(tr.attempts) == 0 || len(tr.attempts) > 2 {
						t.Fatalf("attempts=%d, want 1 or 2 bounded attempts", len(tr.attempts))
					}
					last := tr.attempts[len(tr.attempts)-1]
					last.committed = !last.discarded
					last.editor = append([]string(nil), docs.opened[last.editorStart:]...)
					committed := 0
					for _, rec := range tr.attempts {
						ed := slices.Clone(rec.editor)
						slices.Sort(ed)
						if !slices.Equal(ed, []string{"pkg/dirty.py", "pkg/new.py"}) || !slices.Equal(slices.Compact(rec.disk), []string{"current.py"}) {
							t.Fatalf("attempt %d captures editor=%v disk=%v", rec.attempt, ed, rec.disk)
						}
						if rec.discarded {
							if rec.openDisk != 0 {
								t.Fatalf("discarded attempt %d leaked %d open disk captures", rec.attempt, rec.openDisk)
							}
						} else if rec.committed {
							committed++
							if rec.openDisk != 1 {
								t.Fatalf("committed attempt %d openDisk=%d, want 1", rec.attempt, rec.openDisk)
							}
						}
					}
					if committed != 1 {
						t.Fatalf("committed=%d, want 1", committed)
					}
					attemptsAfterPin = len(tr.attempts)
					editorAfterPin = len(docs.opened)
				} else if len(tr.attempts) != attemptsAfterPin || len(docs.opened) != editorAfterPin {
					// A delivered pin is reused without another scan attempt or capture.
					t.Fatalf("delivered pin reuse performed extra work: attempts %d->%d editor %d->%d", attemptsAfterPin, len(tr.attempts), editorAfterPin, len(docs.opened))
				}
			}
			v.Close()
			for _, rec := range tr.attempts {
				if rec.openDisk != 0 {
					t.Fatalf("attempt %d leaked %d open disk captures after Close", rec.attempt, rec.openDisk)
				}
			}
		})
	}
}

func TestDatabaseInventoryScanAttemptAccountingAndRetry(t *testing.T) {
	ctx := t.Context()
	setup := func(t *testing.T) (string, *DatabaseView, *databaseDrafts) {
		t.Helper()
		root := t.TempDir()
		write := func(rel, text string) {
			full := filepath.Join(root, filepath.FromSlash(rel))
			testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(full), 0o700))
			testutil.FailErr(t, "write", os.WriteFile(full, []byte(text), 0o600))
		}
		write(".gitignore", "ignored/\n")
		write("pkg/current.py", "v1")
		write("pkg/dirty.py", "disk")
		write("ignored/hidden.py", "excluded")
		write("pkg/off.py", "excluded")

		tc := testfixture.Context(root)
		tc.Identity.ProjectID = "p"
		docs := &databaseDrafts{drafts: map[string]tools.EditorDocumentText{
			"pkg/dirty.py":   {ID: "d1", Path: "pkg/dirty.py", RootID: "r1", Revision: 2, Text: "draft", Dirty: true},
			"pkg/new.py":     {ID: "d2", Path: "pkg/new.py", RootID: "r1", Revision: 2, Text: "draft", Dirty: true, Absent: true},
			"ignored/new.py": {ID: "d3", Path: "ignored/new.py", RootID: "r1", Revision: 2, Text: "excluded", Dirty: true, Absent: true},
			"pkg/off.py":     {ID: "d4", Path: "pkg/off.py", RootID: "r1", Revision: 2, Text: "excluded", Dirty: true},
		}}
		tc.Source.EditorDocuments = docs
		v, _, _ := scopedSource(t, root, tc)
		t.Cleanup(v.Close)
		v.Catalog = sourcecatalog.New()
		v.Scope.Filter = func(path string, dir bool) bool { return path != "pkg/off.py" }
		return root, v, docs
	}

	t.Run("stable_single_attempt", func(t *testing.T) {
		_, v, docs := setup(t)
		tr := attachScanTracker(v, docs, nil)
		files, err := v.Files(ctx, graph.ReadsPath)
		testutil.FailErr(t, "first Files", err)
		if len(tr.attempts) != 1 || tr.attempts[0].discarded {
			t.Fatalf("stable scan attempts = %+v, want 1 non-discarded attempt", tr.attempts)
		}
		ed := slices.Clone(docs.opened)
		slices.Sort(ed)
		// Settled disk files are confirmed by observation without a second open;
		// unsettled ones are read a second time during verifyPinned.
		if !slices.Equal(ed, []string{"pkg/dirty.py", "pkg/new.py"}) ||
			len(tr.attempts[0].disk) < 1 || len(tr.attempts[0].disk) > 2 ||
			slices.ContainsFunc(tr.attempts[0].disk, func(name string) bool { return name != "current.py" }) {
			t.Fatalf("stable captures editor=%v disk=%v wantDisk=1..2x[current.py]", ed, tr.attempts[0].disk)
		}
		// Reuse delivered pin: zero additional captures or attempts.
		again, err := v.Files(ctx, graph.ReadsPath)
		testutil.FailErr(t, "second Files", err)
		if !slices.Equal(again, files) || len(tr.attempts) != 1 || len(docs.opened) != 2 {
			t.Fatalf("pin reuse caused extra work: attempts=%d editor=%v", len(tr.attempts), docs.opened)
		}
		v.Close()
		if tr.attempts[0].openDisk != 0 {
			t.Fatalf("committed capture not released on Close: openDisk=%d", tr.attempts[0].openDisk)
		}
	})

	t.Run("changed_file_retries_once_and_discards", func(t *testing.T) {
		root, v, docs := setup(t)
		var openBeforeRetry int
		var tr *scanAttemptTracker
		tr = attachScanTracker(v, docs, func(attempt int, path string) {
			if attempt == 0 && filepath.Base(path) == "current.py" {
				testutil.FailErr(t, "update current.py", os.WriteFile(filepath.Join(root, "pkg", "current.py"), []byte("v2"), 0o600))
				repochangetest.Touch(t, root)
			}
			if attempt == 1 && len(tr.attempts) > 1 {
				openBeforeRetry = tr.attempts[0].openDisk
			}
		})

		files, err := v.Files(ctx, graph.ReadsPath)
		testutil.FailErr(t, "Files after controlled epoch change", err)
		if len(tr.attempts) != 2 || !tr.attempts[0].discarded || tr.attempts[1].discarded {
			t.Fatalf("attempts = %+v, want [discarded, active]", tr.attempts)
		}
		if openBeforeRetry != 0 || tr.attempts[0].openDisk != 0 {
			t.Fatalf("abandoned attempt 0 not released before retry: openBeforeRetry=%d openDisk=%d", openBeforeRetry, tr.attempts[0].openDisk)
		}
		for i, rec := range tr.attempts {
			if !slices.Equal(slices.Compact(rec.disk), []string{"current.py"}) {
				t.Fatalf("attempt %d captures disk=%v", i, rec.disk)
			}
		}
		for _, f := range files {
			if f.Path == "pkg/current.py" {
				raw, err := v.Read(ctx, f)
				testutil.FailErr(t, "Read fresh current.py", err)
				if string(raw) != "v2" {
					t.Fatalf("current.py bytes = %q, want v2", string(raw))
				}
			}
		}
		// Reuse delivered pin: zero additional attempts or captures.
		again, err := v.Files(ctx, graph.ReadsPath)
		testutil.FailErr(t, "repeat Files", err)
		if !slices.Equal(again, files) || len(tr.attempts) != 2 || len(docs.opened) != 4 {
			t.Fatalf("delivered pin reuse performed extra work: attempts=%d editor=%v", len(tr.attempts), docs.opened)
		}
		v.Close()
		if tr.attempts[1].openDisk != 0 {
			t.Fatalf("committed capture not released on Close: openDisk=%d", tr.attempts[1].openDisk)
		}
	})

	t.Run("file_that_keeps_changing_revokes_after_one_retry", func(t *testing.T) {
		root, v, docs := setup(t)
		version := 0
		tr := attachScanTracker(v, docs, func(_ int, path string) {
			if filepath.Base(path) == "current.py" {
				version++
				testutil.FailErr(t, "update current.py", os.WriteFile(filepath.Join(root, "pkg", "current.py"), fmt.Appendf(nil, "version %d", version), 0o600))
				repochangetest.Touch(t, root)
			}
		})
		if _, err := v.Files(ctx, graph.ReadsPath); !errors.Is(err, graph.ErrRevoked) {
			t.Fatalf("Files of a file that keeps changing = %v, want ErrRevoked", err)
		}
		tr.finalizeUncommitted()
		if len(tr.attempts) != 2 {
			t.Fatalf("attempts=%d, want 2 (bounded retry)", len(tr.attempts))
		}
		for _, rec := range tr.attempts {
			if rec.openDisk != 0 {
				t.Fatalf("abandoned attempt %d leaked %d open disk captures", rec.attempt, rec.openDisk)
			}
			ed := slices.Clone(rec.editor)
			slices.Sort(ed)
			if !slices.Equal(ed, []string{"pkg/dirty.py", "pkg/new.py"}) || !slices.Equal(slices.Compact(rec.disk), []string{"current.py"}) {
				t.Fatalf("attempt %d captures editor=%v disk=%v", rec.attempt, ed, rec.disk)
			}
		}
	})
}

func TestDatabaseInventoryFreshnessUnderWithheldDelivery(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	write := func(rel, text string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(full), 0o700))
		testutil.FailErr(t, "write "+rel, os.WriteFile(full, []byte(text), 0o600))
	}
	write(".gitignore", "ignored/\n")
	write("base.go", "package p\n\nfunc Target() {}\n")
	write("ignored/skip.go", "package p\nfunc Ignored() { Target() }\n")
	testutil.FailErr(t, "symlink", os.Symlink(filepath.Join(root, "base.go"), filepath.Join(root, "link.go")))

	// Start a real watcher so repochange.Coverage(root).Complete is true,
	// then warm an isolated catalog generation BEFORE mutations occur and
	// deterministically withhold watcher delivery with a 1-hour debounce.
	repochangetest.Watch(t, root)
	if !repochange.Coverage(root).Complete {
		t.Fatal("expected complete watch coverage for fixture root")
	}
	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	warmCatalog := sourcecatalog.Process()
	roots := []sourcecatalog.Root{{ID: tc.Source.Roots[0].ID, Path: root}}
	_, err := warmCatalog.Snapshot(ctx, "p", roots)
	testutil.FailErr(t, "warm catalog snapshot", err)

	// Block watcher delivery so the catalog remains at the pre-mutation
	// StateReady (!Moving, !Refreshing) generation while coverage stays complete.
	restoreDebounce := sync.OnceFunc(repochange.UseDebounce(ctx, time.Hour))
	t.Cleanup(restoreDebounce)

	// Pin an active reader before any external mutations; its pinned
	// inventory and bytes must remain stable across later mutations.
	pinned, _, _ := scopedSource(t, root, tc)
	defer pinned.Close()
	pinned.Catalog = warmCatalog
	pinnedFiles, err := pinned.Files(ctx, graph.ReadsPath)
	testutil.FailErr(t, "pin active reader", err)
	if len(pinnedFiles) != 1 || pinnedFiles[0].Path != "base.go" {
		t.Fatalf("initial pinned files = %+v, want [base.go]", pinnedFiles)
	}

	observeReady := func(step string) sourcecatalog.Snapshot {
		t.Helper()
		if !repochange.Coverage(root).Complete {
			t.Fatalf("%s: expected complete watch coverage", step)
		}
		snap, err := warmCatalog.Snapshot(ctx, "p", roots)
		testutil.FailErr(t, step+": observe catalog", err)
		if snap.State != sourcecatalog.StateReady || snap.Moving || snap.Refreshing {
			t.Fatalf("%s: warm catalog state=%v moving=%v refreshing=%v, want StateReady/false/false", step, snap.State, snap.Moving, snap.Refreshing)
		}
		return snap
	}

	readView := func(label string, cat *sourcecatalog.Catalog) map[string]string {
		t.Helper()
		v, _, _ := scopedSource(t, root, tc)
		defer v.Close()
		v.Catalog = cat
		files, err := v.Files(ctx, graph.ReadsPath)
		testutil.FailErr(t, label+": Files", err)
		out := make(map[string]string, len(files))
		for _, f := range files {
			raw, err := v.Read(ctx, f)
			testutil.FailErr(t, label+": Read "+f.Path, err)
			out[f.Path] = string(raw)
		}
		return out
	}

	assertMatchesLive := func(step string, wantPaths []string, wantContent map[string]string) {
		t.Helper()
		warm := readView(step+"/warm", warmCatalog)
		var gotPaths []string
		for p := range warm {
			gotPaths = append(gotPaths, p)
		}
		slices.Sort(gotPaths)
		slices.Sort(wantPaths)
		if !slices.Equal(gotPaths, wantPaths) {
			t.Fatalf("%s: got=%v want=%v", step, gotPaths, wantPaths)
		}
		for p, want := range wantContent {
			if warm[p] != want {
				t.Fatalf("%s: %s got=%q want=%q", step, p, warm[p], want)
			}
		}
	}

	// 1. External file creation adding a second-file reference to Target.
	initialRev := observeReady("initial").Revision
	const usageV1 = "package p\n\nfunc Use() { Target() }\n"
	write("usage.go", usageV1)
	if stale := observeReady("create/before"); stale.Revision != initialRev {
		t.Fatalf("create: warm catalog unexpectedly advanced revision %d -> %d while delivery was withheld", initialRev, stale.Revision)
	}
	assertMatchesLive("create", []string{"base.go", "usage.go"}, map[string]string{"usage.go": usageV1})

	// 2. External replacement of usage.go.
	const usageV2 = "package p\n\nfunc UseAgain() { Target() }\n"
	write("usage.go", usageV2)
	assertMatchesLive("replace", []string{"base.go", "usage.go"}, map[string]string{"usage.go": usageV2})

	// 3. External move (rename) usage.go -> moved.go.
	testutil.FailErr(t, "rename", os.Rename(filepath.Join(root, "usage.go"), filepath.Join(root, "moved.go")))
	assertMatchesLive("move", []string{"base.go", "moved.go"}, map[string]string{"moved.go": usageV2})

	// 4. External unlink of moved.go must not fail or return partial results.
	testutil.FailErr(t, "unlink", os.Remove(filepath.Join(root, "moved.go")))
	assertMatchesLive("unlink", []string{"base.go"}, map[string]string{"base.go": "package p\n\nfunc Target() {}\n"})

	// 5. Already active pinned reader retains its original pin intact.
	stillPinned, err := pinned.Files(ctx, graph.ReadsPath)
	testutil.FailErr(t, "pinned reader repeat Files", err)
	if !slices.Equal(stillPinned, pinnedFiles) {
		t.Fatalf("active pinned reader drifted: got %+v want %+v", stillPinned, pinnedFiles)
	}
	pinnedBytes, err := pinned.Read(ctx, stillPinned[0])
	testutil.FailErr(t, "pinned reader Read", err)
	if string(pinnedBytes) != "package p\n\nfunc Target() {}\n" {
		t.Fatalf("active pinned reader bytes = %q", pinnedBytes)
	}

	// 6. Cancelled context fails closed before walking.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	canceledView, _, _ := scopedSource(t, root, tc)
	defer canceledView.Close()
	canceledView.Catalog = warmCatalog
	if _, err := canceledView.Files(cancelCtx, graph.ReadsPath); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Files err = %v, want context.Canceled", err)
	}
}

func TestDatabaseInventoryContinuationUnderUnprovenDelivery(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	const (
		baseV1  = "package p\n\nfunc Target() {}\n"
		baseV2  = "package p\n\nfunc TargetUpdated() {}\n"
		usageV1 = "package p\n\nfunc Use() { Target() }\n"
	)
	testutil.FailErr(t, "write base", os.WriteFile(filepath.Join(root, "base.go"), []byte(baseV1), 0o600))
	testutil.FailErr(t, "write usage", os.WriteFile(filepath.Join(root, "usage.go"), []byte(usageV1), 0o600))
	repochangetest.Watch(t, root)
	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"

	// Warm a stale catalog (missing usage.go? No, with both files, then verify
	// unproven delivery never reuses it even across narrow-to-wide access).
	cat := sourcecatalog.New()
	_, err := cat.Snapshot(ctx, "p", []sourcecatalog.Root{{ID: tc.Source.Roots[0].ID, Path: root}})
	testutil.FailErr(t, "warm snapshot", err)

	t.Run("stable_narrow_to_wide", func(t *testing.T) {
		v, _, _ := scopedSource(t, root, tc)
		defer v.Close()
		v.Catalog = cat

		gotA, err := v.FilesAt(ctx, graph.ReadsPath, "base.go")
		testutil.FailErr(t, "FilesAt(base.go)", err)
		if len(gotA) != 1 || gotA[0].Path != "base.go" {
			t.Fatalf("FilesAt(base.go) = %+v", gotA)
		}
		gotMissing, err := v.FilesAt(ctx, graph.ReadsPath, "absent.go")
		testutil.FailErr(t, "FilesAt(absent.go)", err)
		if len(gotMissing) != 0 {
			t.Fatalf("FilesAt(absent.go) = %+v, want empty", gotMissing)
		}
		gotB, err := v.FilesAt(ctx, graph.ReadsPath, "usage.go")
		testutil.FailErr(t, "FilesAt(usage.go)", err)
		if len(gotB) != 1 || gotB[0].Path != "usage.go" {
			t.Fatalf("FilesAt(usage.go) = %+v", gotB)
		}
		all, err := v.Files(ctx, graph.ReadsPath)
		testutil.FailErr(t, "Files() after FilesAt", err)
		var paths []string
		for _, f := range all {
			paths = append(paths, f.Path)
		}
		slices.Sort(paths)
		if !slices.Equal(paths, []string{"base.go", "usage.go"}) {
			t.Fatalf("Files() = %v, want [base.go usage.go]", paths)
		}
	})

	t.Run("positive_pin_modified_revokes_expansion", func(t *testing.T) {
		subRoot := t.TempDir()
		testutil.FailErr(t, "write base", os.WriteFile(filepath.Join(subRoot, "base.go"), []byte(baseV1), 0o600))
		testutil.FailErr(t, "write usage", os.WriteFile(filepath.Join(subRoot, "usage.go"), []byte(usageV1), 0o600))
		subTC := testfixture.Context(subRoot)
		subTC.Identity.ProjectID = "p"
		v, _, _ := scopedSource(t, subRoot, subTC)
		defer v.Close()
		v.Catalog = sourcecatalog.New()

		gotA, err := v.FilesAt(ctx, graph.ReadsPath, "base.go")
		testutil.FailErr(t, "pin base.go", err)
		testutil.FailErr(t, "mutate base.go", os.WriteFile(filepath.Join(subRoot, "base.go"), []byte(baseV2), 0o600))

		if _, err := v.FilesAt(ctx, graph.ReadsPath, "usage.go"); !errors.Is(err, graph.ErrRevoked) {
			t.Fatalf("FilesAt(usage.go) after base.go mutation = %v, want ErrRevoked", err)
		}
		if _, err := v.Files(ctx, graph.ReadsPath); !errors.Is(err, graph.ErrRevoked) {
			t.Fatalf("Files() after base.go mutation = %v, want ErrRevoked", err)
		}
		// Expansion cannot replace the original pin or authorize stale bytes.
		testutil.FailErr(t, "original pin", v.ValidateCapture(ctx, gotA[0]))
		if raw, err := v.Read(ctx, gotA[0]); !errors.Is(err, graph.ErrRevoked) || raw != nil {
			t.Fatalf("read after replacement = %q, %v", raw, err)
		}
	})

	t.Run("negative_lookup_created_revokes_expansion", func(t *testing.T) {
		subRoot := t.TempDir()
		testutil.FailErr(t, "write base", os.WriteFile(filepath.Join(subRoot, "base.go"), []byte(baseV1), 0o600))
		subTC := testfixture.Context(subRoot)
		subTC.Identity.ProjectID = "p"
		v, _, _ := scopedSource(t, subRoot, subTC)
		defer v.Close()
		v.Catalog = sourcecatalog.New()

		gotMissing, err := v.FilesAt(ctx, graph.ReadsPath, "added.go")
		testutil.FailErr(t, "negative lookup added.go", err)
		if len(gotMissing) != 0 {
			t.Fatalf("expected absent added.go, got %+v", gotMissing)
		}
		testutil.FailErr(t, "create added.go", os.WriteFile(filepath.Join(subRoot, "added.go"), []byte(usageV1), 0o600))

		if _, err := v.FilesAt(ctx, graph.ReadsPath, "base.go"); !errors.Is(err, graph.ErrRevoked) {
			t.Fatalf("FilesAt(base.go) after prior negative appeared = %v, want ErrRevoked", err)
		}
		if _, err := v.Files(ctx, graph.ReadsPath); !errors.Is(err, graph.ErrRevoked) {
			t.Fatalf("Files() after prior negative appeared = %v, want ErrRevoked", err)
		}
	})
}

// A prefix that was listed completely stays complete for the whole view: a
// file that joins it revokes the view, and one the view cannot list does not.
func TestDatabaseInventoryPrefixListingStaysComplete(t *testing.T) {
	const src = "package p\n"
	for _, tc := range []struct {
		joins   string
		content string
		revokes bool
	}{
		{"in/new.go", src, true},
		{"IN2/new.go", src, true}, // prefixes ignore ASCII case
		{"in/deep/er/new.go", src, true},
		{"out/new.go", src, false},
		{"in/notes.bin", "x", false},
		{"in/.hidden.go", src, false},
		{"in/skipped/new.go", src, false}, // ignored by the repository
	} {
		t.Run(tc.joins, func(t *testing.T) {
			root := t.TempDir()
			write := func(rel, text string) {
				full := filepath.Join(root, filepath.FromSlash(rel))
				testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(full), 0o700))
				testutil.FailErr(t, "write "+rel, os.WriteFile(full, []byte(text), 0o600))
			}
			write("in/a.go", src)
			write("other.go", src)
			write(".gitignore", "skipped/\n")
			toolCtx := testfixture.Context(root)
			toolCtx.Identity.ProjectID = "p"
			v, _, _ := scopedSource(t, root, toolCtx)
			defer v.Close()
			v.Catalog = sourcecatalog.New()
			listed, err := v.FilesUnder(t.Context(), graph.ReadsPath, "in")
			testutil.FailErr(t, "list prefix", err)
			if len(listed) != 1 {
				t.Fatalf("listed %+v, want in/a.go", listed)
			}
			write(tc.joins, tc.content)
			if _, err := v.FilesAt(t.Context(), graph.ReadsPath, "other.go"); errors.Is(err, graph.ErrRevoked) != tc.revokes {
				t.Fatalf("next statement after %s joined: %v, want revoked %v", tc.joins, err, tc.revokes)
			}
		})
	}
}

// A listing cut short by the file limit says nothing about the paths it did
// not reach: each path lookup proves its own presence or absence.
func TestDatabaseInventoryPathLookupAfterPartialListing(t *testing.T) {
	root := t.TempDir()
	names := []string{"a.go", "b.go", "c.go", "d.go"}
	for _, name := range names {
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(root, name), []byte("package p\n"), 0o600))
	}
	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	v, _, _ := scopedSource(t, root, tc)
	defer v.Close()
	v.Catalog = sourcecatalog.New()
	v.MaxFiles = len(names) - 1
	all, err := v.Files(t.Context(), graph.ReadsPath)
	if !errors.Is(err, graph.ErrInventoryPartial) || len(all) != v.MaxFiles {
		t.Fatalf("listed %d files: %v, want a partial listing of %d", len(all), err, v.MaxFiles)
	}
	for _, name := range names {
		got, err := v.FilesAt(t.Context(), graph.ReadsPath, name)
		if len(got) == 1 && err == nil {
			continue
		}
		if len(got) != 0 || !errors.Is(err, graph.ErrInventoryPartial) {
			t.Errorf("present %s: %+v, %v", name, got, err)
		}
	}
	got, err := v.FilesAt(t.Context(), graph.ReadsPath, "absent.go")
	testutil.FailErr(t, "look up an absent path", err)
	if len(got) != 0 {
		t.Errorf("absent path listed %+v", got)
	}
}

const (
	continuationBase  = "package p\n\nfunc Target() {}\n"
	continuationUsage = "package p\n\nfunc Use() { Target() }\n"
)

// continuationView lists root with no watcher proof, so every absence it has
// answered is checked again before it lists more.
func continuationView(t *testing.T, root string) *DatabaseView {
	t.Helper()
	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	v, _, _ := scopedSource(t, root, tc)
	t.Cleanup(v.Close)
	v.Catalog = sourcecatalog.New()
	return v
}

// Compare stable negatives across missing components, non-directory
// ancestors, and excluded symlink directories/files both before and after
// populating the outside target — outcome must be identical and never probe
// or admit outside content.
func TestAbsentPathsNeverProbeLinkTargets(t *testing.T) {
	ctx := t.Context()
	for _, populatedTarget := range []bool{false, true} {
		label := "empty_link_target"
		if populatedTarget {
			label = "populated_link_target"
		}
		t.Run(label, func(t *testing.T) {
			root := t.TempDir()
			outside := t.TempDir()
			testutil.FailErr(t, "write base", os.WriteFile(filepath.Join(root, "base.go"), []byte(continuationBase), 0o600))
			testutil.FailErr(t, "write usage", os.WriteFile(filepath.Join(root, "usage.go"), []byte(continuationUsage), 0o600))
			if populatedTarget {
				testutil.FailErr(t, "write outside", os.WriteFile(filepath.Join(outside, "secret.go"), []byte(continuationUsage), 0o600))
			}
			testutil.FailErr(t, "symlink dir", os.Symlink(outside, filepath.Join(root, "linkdir")))
			testutil.FailErr(t, "symlink file", os.Symlink(filepath.Join(outside, "secret.go"), filepath.Join(root, "linkfile.go")))

			v := continuationView(t, root)

			for neg, want := range map[string]error{
				"missing/dir/a.go":  nil,
				"base.go/child.go":  nil,
				"linkdir/secret.go": graph.ErrInventoryPartial,
				"linkfile.go":       graph.ErrInventoryPartial,
			} {
				got, err := v.FilesAt(ctx, graph.ReadsPath, neg)
				if len(got) != 0 || !errors.Is(err, want) {
					t.Fatalf("FilesAt(%s) = %+v, %v; want no file and %v", neg, got, err, want)
				}
			}

			gotBase, err := v.FilesAt(ctx, graph.ReadsPath, "base.go")
			testutil.FailErr(t, "FilesAt(base.go) after confined negatives", err)
			if len(gotBase) != 1 || gotBase[0].Path != "base.go" {
				t.Fatalf("FilesAt(base.go) = %+v", gotBase)
			}
			all, err := v.Files(ctx, graph.ReadsPath)
			testutil.FailErr(t, "Files() after confined negatives", err)
			var paths []string
			for _, f := range all {
				paths = append(paths, f.Path)
			}
			slices.Sort(paths)
			if !slices.Equal(paths, []string{"base.go", "usage.go"}) {
				t.Fatalf("Files() = %v, want [base.go usage.go]", paths)
			}
		})
	}
}

// Controlled ancestor replacement mid-walk: after step 0 opens "sub",
// replace root/sub with a symlink to an outside directory (empty, populated
// with inner/target.go, or mode 0000 unreadable). The held directory
// descriptor keeps verification inside the original directory with zero
// outside metadata probe and identical non-revoking outcomes.
func TestAbsentPathCheckStaysInOpenedDirectory(t *testing.T) {
	ctx := t.Context()
	for _, outsideMode := range []string{"empty", "populated", "unreadable"} {
		t.Run("ancestor_replaced_mid_walk_"+outsideMode, func(t *testing.T) {
			root := t.TempDir()
			outside := t.TempDir()
			backup := filepath.Join(t.TempDir(), "sub-orig")
			testutil.FailErr(t, "write base", os.WriteFile(filepath.Join(root, "base.go"), []byte(continuationBase), 0o600))
			testutil.FailErr(t, "mkdir sub/inner", os.MkdirAll(filepath.Join(root, "sub", "inner"), 0o700))
			switch outsideMode {
			case "populated":
				testutil.FailErr(t, "mkdir outside/inner", os.MkdirAll(filepath.Join(outside, "inner"), 0o700))
				testutil.FailErr(t, "write outside target", os.WriteFile(filepath.Join(outside, "inner", "target.go"), []byte(continuationUsage), 0o600))
			case "unreadable":
				testutil.FailErr(t, "mkdir outside/inner", os.MkdirAll(filepath.Join(outside, "inner"), 0o700))
				testutil.FailErr(t, "chmod outside 0000", os.Chmod(outside, 0o000))
				t.Cleanup(func() { _ = os.Chmod(outside, 0o700) })
			}

			v := continuationView(t, root)

			got, err := v.FilesAt(ctx, graph.ReadsPath, "sub/inner/target.go")
			testutil.FailErr(t, "FilesAt(sub/inner/target.go)", err)
			if len(got) != 0 {
				t.Fatalf("expected absent sub/inner/target.go, got %+v", got)
			}

			swapped := false
			v.pinned.beforeStep = func(step int, part string) {
				if step == 1 && part == "inner" && !swapped {
					swapped = true
					testutil.FailErr(t, "move sub aside", os.Rename(filepath.Join(root, "sub"), backup))
					testutil.FailErr(t, "symlink sub to outside", os.Symlink(outside, filepath.Join(root, "sub")))
				}
			}

			gotBase, err := v.FilesAt(ctx, graph.ReadsPath, "base.go")
			testutil.FailErr(t, "FilesAt(base.go) during ancestor replacement", err)
			if !swapped {
				t.Fatal("expected controlled ancestor swap to run during verifyNegativePath")
			}
			if len(gotBase) != 1 || gotBase[0].Path != "base.go" {
				t.Fatalf("FilesAt(base.go) = %+v", gotBase)
			}
		})
	}
}

// Controlled root replacement between validation and continuation
// acquisition: swap the root path itself to a symlink pointing outside
// (empty, populated with sub/inner/target.go, or mode 0000 unreadable).
// Verification must fail closed with ErrRevoked in all three modes before
// probing any child inside the outside directory.
func TestAbsentPathCheckRefusesReplacedRoot(t *testing.T) {
	ctx := t.Context()
	for _, outsideMode := range []string{"empty", "populated", "unreadable"} {
		t.Run("root_replaced_before_acquire_"+outsideMode, func(t *testing.T) {
			parent := t.TempDir()
			root := filepath.Join(parent, "root")
			backup := filepath.Join(parent, "root-orig")
			outside := t.TempDir()
			testutil.FailErr(t, "mkdir root", os.MkdirAll(filepath.Join(root, "sub", "inner"), 0o700))
			testutil.FailErr(t, "write base", os.WriteFile(filepath.Join(root, "base.go"), []byte(continuationBase), 0o600))
			switch outsideMode {
			case "populated":
				testutil.FailErr(t, "mkdir outside/sub/inner", os.MkdirAll(filepath.Join(outside, "sub", "inner"), 0o700))
				testutil.FailErr(t, "write outside target", os.WriteFile(filepath.Join(outside, "sub", "inner", "target.go"), []byte(continuationUsage), 0o600))
			case "unreadable":
				testutil.FailErr(t, "chmod outside 0000", os.Chmod(outside, 0o000))
				t.Cleanup(func() { _ = os.Chmod(outside, 0o700) })
			}

			v := continuationView(t, root)

			got, err := v.FilesAt(ctx, graph.ReadsPath, "sub/inner/target.go")
			testutil.FailErr(t, "FilesAt(sub/inner/target.go)", err)
			if len(got) != 0 {
				t.Fatalf("expected absent sub/inner/target.go, got %+v", got)
			}

			swapped := false
			walkedChild := false
			v.pinned.beforeOpen = func() {
				if !swapped {
					swapped = true
					testutil.FailErr(t, "move root aside", os.Rename(root, backup))
					testutil.FailErr(t, "symlink root to outside", os.Symlink(outside, root))
				}
			}
			v.pinned.beforeStep = func(int, string) {
				walkedChild = true
			}

			if _, err := v.FilesAt(ctx, graph.ReadsPath, "base.go"); !errors.Is(err, graph.ErrRevoked) {
				t.Fatalf("FilesAt(base.go) after root replacement (%s) = %v, want ErrRevoked", outsideMode, err)
			}
			if !swapped {
				t.Fatal("expected controlled root swap to run before root acquisition")
			}
			if walkedChild {
				t.Fatalf("verifyNegativePath probed child under replaced outside root (%s)", outsideMode)
			}
		})
	}
}

// Genuine visible creation underneath a previously missing component still
// revokes expansion.
func TestCreatedPathRevokesItsAbsence(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	testutil.FailErr(t, "write base", os.WriteFile(filepath.Join(root, "base.go"), []byte(continuationBase), 0o600))
	v := continuationView(t, root)

	got, err := v.FilesAt(ctx, graph.ReadsPath, "sub/new.go")
	testutil.FailErr(t, "FilesAt(sub/new.go)", err)
	if len(got) != 0 {
		t.Fatalf("expected absent sub/new.go, got %+v", got)
	}
	testutil.FailErr(t, "mkdir sub", os.MkdirAll(filepath.Join(root, "sub"), 0o700))
	testutil.FailErr(t, "write sub/new.go", os.WriteFile(filepath.Join(root, "sub", "new.go"), []byte(continuationUsage), 0o600))
	if _, err := v.FilesAt(ctx, graph.ReadsPath, "base.go"); !errors.Is(err, graph.ErrRevoked) {
		t.Fatalf("FilesAt(base.go) after visible creation = %v, want ErrRevoked", err)
	}
}

func TestDatabaseInventorySeesAdditionsAfterCatalogSnapshot(t *testing.T) {
	root := t.TempDir()
	ctx := t.Context()
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(root, "a.go"), []byte("package p\n"), 0o600))
	repochangetest.Watch(t, root)
	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	cat := sourcecatalog.New()
	_, err := cat.Snapshot(ctx, "p", []sourcecatalog.Root{{ID: tc.Source.Roots[0].ID, Path: root}})
	testutil.FailErr(t, "warm snapshot", err)
	v, _, _ := scopedSource(t, root, tc)
	defer v.Close()
	v.Catalog = cat
	testutil.FailErr(t, "add after snapshot", os.WriteFile(filepath.Join(root, "b.go"), []byte("package p\n"), 0o600))
	files, err := v.Files(ctx, graph.ReadsPath)
	testutil.FailErr(t, "list after addition", err)
	if len(files) != 2 || files[0].Path != "a.go" || files[1].Path != "b.go" {
		t.Fatalf("live listing = %v", files)
	}
}

// A watcher can report a write long after it happened. Such a report changes
// nothing that a view read, so it refuses nothing, whichever statement it reaches
// and however the listing was made. A file that did change refuses the view, and
// a new one refuses a view that has listed the project without it.
func TestLateReportsRefuseNothing(t *testing.T) {
	statements := map[string]func(context.Context, *DatabaseView) error{
		"a path": func(ctx context.Context, v *DatabaseView) error {
			_, err := v.FilesAt(ctx, graph.ReadsPath, "a.go")
			return err
		},
		"a hidden": func(ctx context.Context, v *DatabaseView) error {
			_, err := v.FilesAt(ctx, graph.ReadsPath, ".hidden.go")
			return err
		},
		"a listing": func(ctx context.Context, v *DatabaseView) error { _, err := v.Files(ctx, graph.ReadsPath); return err },
	}
	for _, notify := range []bool{false, true} {
		for _, reported := range []string{"first statement", "between statements", "later statement"} {
			for _, order := range [][2]string{{"a path", "a listing"}, {"a listing", "a hidden"}} {
				for _, written := range []string{"", "a.go", "new.go"} {
					if written != "" && reported == "first statement" {
						continue // The first statement reads again: see the retry test.
					}
					refused := written == "a.go" || written == "new.go" && (order[0] == "a listing" || reported == "later statement" && order[1] == "a listing")
					t.Run(fmt.Sprintf("notify=%v/%s/%s first/written=%s", notify, reported, order[0], written), func(t *testing.T) {
						ctx, root := t.Context(), t.TempDir()
						for _, name := range []string{"a.go", "b.go", ".hidden.go"} {
							testutil.FailErr(t, "write", os.WriteFile(filepath.Join(root, name), []byte("package p\n"), 0o600))
						}
						repochangetest.Watch(t, root)
						tc := testfixture.Context(root)
						tc.Identity.ProjectID = "p"
						v, _, _ := scopedSource(t, root, tc)
						defer v.Close()
						catalog := sourcecatalog.New()
						v.Catalog = catalog
						report := func() {
							event := repochange.Event{ProjectDir: root, Kind: repochange.WorktreeChanged, Source: repochange.SourceWatcher}
							if written != "" {
								event.Paths = []string{written}
								testutil.FailErr(t, "change", os.WriteFile(filepath.Join(root, written), []byte("package p // changed\n"), 0o600))
							}
							if !notify {
								return
							}
							repochange.Notify(ctx, event)
							catalog.InvalidateRootChange(root, event.Paths, repochange.StructuralPaths(event))
						}
						capture, during := v.Capture, false
						v.Capture = func(ctx context.Context, name string) (sourceview.InventoryCapture, error) {
							if during {
								report()
							}
							return capture(ctx, name)
						}
						during = reported == "first statement"
						testutil.FailErr(t, "first statement", statements[order[0]](ctx, v))
						if reported == "between statements" {
							report()
						}
						during = reported == "later statement"
						if err := statements[order[1]](ctx, v); errors.Is(err, graph.ErrRevoked) != refused {
							t.Fatalf("later statement: %v, want refused %v", err, refused)
						}
					})
				}
			}
		}
	}
}

func TestPinnedFileRejectsReplacedParent(t *testing.T) {
	for _, link := range []bool{false, true} {
		t.Run(fmt.Sprintf("link=%t", link), func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "src")
			testutil.FailErr(t, "make folder", os.Mkdir(dir, 0o700))
			testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(dir, "p.go"), []byte("package p"), 0o600))
			v, _, _, _ := newBoundedDatabaseView(t, root, 64<<20)
			files, err := v.Files(t.Context(), graph.ReadsPath)
			testutil.FailErr(t, "list files", err)
			if len(files) != 1 {
				t.Fatalf("listed %v", files)
			}
			if _, err := v.Read(t.Context(), files[0]); err != nil {
				testutil.FailErr(t, "read before replacement", err)
			}
			testutil.FailErr(t, "move folder", os.Rename(dir, filepath.Join(root, "saved")))
			if link {
				testutil.FailErr(t, "link outside root", os.Symlink(t.TempDir(), dir))
			} else {
				testutil.FailErr(t, "replace with file", os.WriteFile(dir, nil, 0o600))
			}
			if data, err := v.Read(t.Context(), files[0]); !errors.Is(err, graph.ErrRevoked) || data != nil {
				t.Fatalf("after replacement got %q, %v", data, err)
			}
		})
	}
}

// A file moved during the first walk from an unvisited folder into an
// already-visited folder must never produce a complete answer missing it.
func TestFirstWalkRefusesFileMovedFromUnvisitedToVisitedFolder(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{"a/first.py", "z/moved.py"} {
		full := filepath.Join(root, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(full), 0o700))
		testutil.FailErr(t, "write", os.WriteFile(full, []byte("def f(): pass\n"), 0o600))
	}
	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	v, _, _ := scopedSource(t, root, tc)
	defer v.Close()
	moved := false
	baseCapture := v.Capture
	v.Capture = func(ctx context.Context, abs string) (sourceview.InventoryCapture, error) {
		if !moved && filepath.Base(abs) == "first.py" {
			moved = true
			testutil.FailErr(t, "move", os.Rename(filepath.Join(root, "z", "moved.py"), filepath.Join(root, "a", "moved.py")))
		}
		return baseCapture(ctx, abs)
	}
	files, err := v.Files(t.Context(), graph.ReadsPath)
	if err != nil {
		if !errors.Is(err, graph.ErrRevoked) {
			t.Fatalf("unexpected error: %v", err)
		}
		return
	}
	var names []string
	for _, f := range files {
		names = append(names, f.Path)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"a/first.py", "a/moved.py"}) {
		t.Fatalf("complete first walk missed moved file: got %v", names)
	}
}
