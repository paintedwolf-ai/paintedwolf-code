package navcapture_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
)

func overlayManifest(scope string, files int) navcapture.CaptureManifest {
	m := navcapture.CaptureManifest{ScopeID: scope, RootID: "r1", ViewID: "primary", Revision: 1, Enumerated: true}
	for i := range files {
		m.Files = append(m.Files, navcapture.PinnedFile{
			RootID: "r1", RootPath: "/r1", Path: fmt.Sprintf("dir/file%03d.go", i), OverlayBytes: []byte(fmt.Sprintf("package p%d", i)),
		})
	}
	return m
}

func threeCalls(context.Context, string, []byte) (navcapture.FileCapture, error) {
	return navcapture.FileCapture{Language: "go", Calls: []navcapture.CaptureCall{
		{Name: "Target", Line: 1, StartByte: 1, EndByte: 7}, {Name: "Target", Line: 2, StartByte: 11, EndByte: 17}, {Name: "Target", Line: 3, StartByte: 21, EndByte: 27},
	}}, nil
}

func targetReach(m navcapture.CaptureManifest, analyze navcapture.CaptureAnalyzer) navcapture.ReachRequest {
	return navcapture.ReachRequest{Manifest: m, Language: "go", TargetNames: []string{"Target"}, Analyzer: analyze}
}

// Memory may run out after any file, or partway through one. Whatever the list
// says it found is what it shows.
func TestListNeverCountsWhatItDoesNotShow(t *testing.T) {
	manifest := overlayManifest("scope", 12)
	partial := 0
	for budget := int64(2 << 10); budget < 12<<10; budget += 97 {
		idx := navcapture.NewCaptureIndex(nil, nil, 0, budget)
		prep := idx.StartPreparation(t.Context(), targetReach(manifest, threeCalls))
		<-prep.Done()
		got := prep.Snapshot()
		files := map[string]int{}
		for _, row := range got.Rows {
			files[row.Path]++
		}
		if got.DistinctFiles != len(files) || got.DistinctSites != len(got.Rows) {
			t.Fatalf("budget %d: counted %d files and %d calls, shows %d and %d", budget, got.DistinctFiles, got.DistinctSites, len(files), len(got.Rows))
		}
		for path, rows := range files {
			if rows != 3 {
				t.Fatalf("budget %d: %s shows %d of its 3 calls", budget, path, rows)
			}
		}
		if len(files) > 0 && len(files) < len(manifest.Files) {
			partial++
		}
		prep.Unsubscribe()
		if held := idx.Stats().ActiveBuildBytes; held != 0 {
			t.Fatalf("budget %d: %d bytes still held after the list ended", budget, held)
		}
	}
	if partial == 0 {
		t.Fatal("no budget ran out between two files")
	}
}

// Parsed files that other notes use stay when a list is refused for its size.
func TestRefusedListLeavesParsedFilesAlone(t *testing.T) {
	idx := navcapture.NewCaptureIndex(nil, nil, 0, 64<<10)
	idx.LookupReach(t.Context(), targetReach(overlayManifest("scope", 20), threeCalls))
	before := idx.Stats()
	if before.Entries != 20 {
		t.Fatalf("cached %d of 20 files", before.Entries)
	}
	huge := overlayManifest("huge", 4)
	for i := range huge.Files {
		huge.Files[i].Path = strings.Repeat("d/", 16<<10) + huge.Files[i].Path
	}
	prep := idx.StartPreparation(t.Context(), targetReach(huge, threeCalls))
	defer prep.Unsubscribe()
	<-prep.Done()
	if got := prep.Snapshot(); got.Coverage.PartialReason != "quota_cap" {
		t.Fatalf("a list larger than the budget was admitted: %+v", got.Coverage)
	}
	if after := idx.Stats(); after.Entries != before.Entries || after.Evictions != before.Evictions {
		t.Fatalf("a refused list cost the cache %d files", before.Entries-after.Entries)
	}
}

// Closing a project races with the lists being made for it.
func TestEveryByteComesBackWhenAScopeEndsAsListsStart(t *testing.T) {
	idx := navcapture.NewCaptureIndex(nil, nil, 0, 1<<20)
	manifest := overlayManifest("scope", 8)
	var wg sync.WaitGroup
	for range 200 {
		wg.Go(func() {
			prep := idx.StartPreparation(t.Context(), targetReach(manifest, threeCalls))
			<-prep.Done()
			prep.Unsubscribe()
		})
		wg.Go(func() { idx.InvalidateScope("scope") })
	}
	wg.Wait()
	if held := idx.Stats().ActiveBuildBytes; held != 0 {
		t.Fatalf("%d bytes were never given back", held)
	}
}

// A tool's call leaves when its own time is over, even while a parse that does
// not notice its cancellation still runs.
func TestToolCallLeavesWhileItsParseStillRuns(t *testing.T) {
	idx := navcapture.NewCaptureIndex(nil, nil, 0, 0)
	started, release, ended := make(chan struct{}), make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	returned := make(chan navcapture.ReachResult, 1)
	go func() {
		returned <- idx.LookupReach(ctx, targetReach(overlayManifest("scope", 1), func(context.Context, string, []byte) (navcapture.FileCapture, error) {
			defer close(ended)
			close(started)
			<-release
			return threeCalls(ctx, "", nil)
		}))
	}()
	<-started
	cancel()
	got := <-returned
	select {
	case <-ended:
		t.Fatal("the call waited for the parse")
	default:
	}
	close(release)
	<-ended
	if len(got.Rows) != 0 || got.Coverage.Complete {
		t.Fatalf("a call that left early reports a result: %+v", got)
	}
}

// A tool's call does its own parse when the one under way belongs to
// background work, which may be waiting for its turn.
func TestToolCallDoesNotWaitForBackgroundWork(t *testing.T) {
	idx := navcapture.NewCaptureIndex(nil, nil, 0, 0)
	manifest := overlayManifest("scope", 1)
	started, release := make(chan struct{}), make(chan struct{})
	prep := idx.StartPreparation(t.Context(), targetReach(manifest, func(ctx context.Context, path string, src []byte) (navcapture.FileCapture, error) {
		close(started)
		<-release
		return threeCalls(ctx, path, src)
	}))
	defer prep.Unsubscribe()
	defer close(release)
	<-started
	if got := idx.LookupReach(t.Context(), targetReach(manifest, threeCalls)); !got.Coverage.Complete || len(got.Rows) != 3 {
		t.Fatalf("the call did not finish on its own: %+v", got.Coverage)
	}
}

// A withheld file is never read or named, warm or cold, and the list says that
// it is not complete.
func TestWithheldFileIsNeitherReadNorNamed(t *testing.T) {
	idx := navcapture.NewCaptureIndex(nil, nil, 0, 0)
	open := overlayManifest("scope", 3)
	idx.LookupReach(t.Context(), targetReach(open, threeCalls))

	ruled := overlayManifest("scope", 4)
	ruled.PathRules = "rules"
	for _, i := range []int{1, 3} { // one cached above, one never read
		ruled.Files[i].Withheld = true
	}
	check := func(how string, got navcapture.ReachResult) {
		t.Helper()
		for _, row := range got.Rows {
			if row.Path == ruled.Files[1].Path || row.Path == ruled.Files[3].Path {
				t.Fatalf("%s names %s", how, row.Path)
			}
		}
		if got.DistinctFiles != 2 || got.Coverage.SkippedFiles != 2 || got.Coverage.Complete {
			t.Fatalf("%s: %d files, %+v", how, got.DistinctFiles, got.Coverage)
		}
	}
	refuse := func(context.Context, string, []byte) (navcapture.FileCapture, error) {
		t.Error("a withheld file was read")
		return navcapture.FileCapture{}, errors.New("withheld")
	}
	// A list made before the rule applied must not serve one made after.
	earlier := idx.StartPreparation(t.Context(), targetReach(open, threeCalls))
	defer earlier.Unsubscribe()
	check("lookup", idx.LookupReach(t.Context(), targetReach(ruled, refuse)))
	for range 2 { // the second joins the first
		prep := idx.StartPreparation(t.Context(), targetReach(ruled, refuse))
		defer prep.Unsubscribe()
		<-prep.Done()
		check("list", prep.Snapshot())
	}
}
