package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestStreamingSurveyVisitsEveryBatchAndHonorsCancellation(t *testing.T) {
	root := t.TempDir()
	wantFiles := make(map[string]bool, 1025)
	for i := range 1025 {
		name := fmt.Sprintf("entry-%05d", i)
		wantFiles[name] = true
		testutil.FailErr(t, "seed wide directory", os.WriteFile(filepath.Join(root, name), nil, 0600))
	}
	testutil.FailErr(t, "seed hidden entry", os.WriteFile(filepath.Join(root, ".hidden-entry"), nil, 0600))
	outside := t.TempDir()
	testutil.FailErr(t, "seed linked child", os.WriteFile(filepath.Join(outside, "linked-child"), nil, 0600))
	testutil.FailErr(t, "seed directory symlink", os.Symlink(outside, filepath.Join(root, "linked-dir")))

	type entryKind struct {
		isDir     bool
		isSymlink bool
	}
	seen := make(map[string]entryKind, 1026)
	testutil.FailErr(t, "stream wide directory", SurveyWalk(t.Context(), root, SurveyOptions{Stream: true}, func(entry SurveyEntry) (SurveyAction, error) {
		if _, dup := seen[entry.Rel]; dup {
			t.Fatalf("duplicate streamed entry: %q", entry.Rel)
		}
		seen[entry.Rel] = entryKind{isDir: entry.IsDir, isSymlink: entry.IsSymlink}
		return SurveyContinue, nil
	}))
	if len(seen) != len(wantFiles)+1 {
		t.Fatalf("streamed %d distinct entries, want %d", len(seen), len(wantFiles)+1)
	}
	for name := range wantFiles {
		kind, ok := seen[name]
		if !ok || kind.isDir || kind.isSymlink {
			t.Fatalf("regular entry %q: present=%v kind=%+v", name, ok, kind)
		}
	}
	if linkKind, ok := seen["linked-dir"]; !ok || linkKind.isDir || !linkKind.isSymlink {
		t.Fatalf("symlink entry linked-dir: present=%v kind=%+v", ok, linkKind)
	}
	if _, ok := seen[".hidden-entry"]; ok {
		t.Fatal("hidden entry was visited despite IncludeHidden=false")
	}
	if _, ok := seen["linked-dir/linked-child"]; ok {
		t.Fatal("streaming survey descended through directory symlink")
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	count := 0
	err := SurveyWalk(ctx, root, SurveyOptions{Stream: true}, func(SurveyEntry) (SurveyAction, error) { count++; cancel(); return SurveyContinue, nil })
	if !errors.Is(err, context.Canceled) || count != 1 {
		t.Fatalf("cancellation count=%d error=%v", count, err)
	}
}

func TestSurveyReadFailuresRemainVisibleWhileSiblingsContinue(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream_%v", stream), func(t *testing.T) {
			root := t.TempDir()
			testutil.FailErr(t, "seed disappearing directory", os.Mkdir(filepath.Join(root, "gone"), 0700))
			testutil.FailErr(t, "seed readable sibling", os.WriteFile(filepath.Join(root, "kept"), nil, 0600))
			var boundaries []SurveyBoundary
			kept := false
			err := SurveyWalk(t.Context(), root, SurveyOptions{Stream: stream, OnBoundary: func(b SurveyBoundary) { boundaries = append(boundaries, b) }}, func(entry SurveyEntry) (SurveyAction, error) {
				if entry.Rel == "gone" {
					testutil.FailErr(t, "remove discovered directory", os.Remove(entry.Abs))
				}
				if entry.Rel == "kept" {
					kept = true
				}
				return SurveyContinue, nil
			})
			testutil.FailErr(t, "survey readable portions", err)
			if !kept || len(boundaries) != 1 || boundaries[0].Reason != BoundaryUnreadable || boundaries[0].Rel != "gone" {
				t.Fatalf("lost read failure or sibling: kept=%v boundaries=%v", kept, boundaries)
			}
		})
	}
}
