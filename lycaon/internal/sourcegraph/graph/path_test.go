package graph

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

type cappedPathLease struct {
	*lease
	maxFiles int
	atCalls  []string
}

func (l *cappedPathLease) Files(ctx context.Context, reads Reads) ([]File, error) {
	all, err := l.lease.Files(ctx, reads)
	if err != nil && !errors.Is(err, ErrInventoryPartial) {
		return nil, err
	}
	slices.SortFunc(all, func(a, b File) int {
		if a.Path < b.Path {
			return -1
		}
		if a.Path > b.Path {
			return 1
		}
		return 0
	})
	if l.maxFiles > 0 && len(all) > l.maxFiles {
		return all[:l.maxFiles], ErrInventoryPartial
	}
	return all, err
}

func (l *cappedPathLease) Lists(string) bool { return true }

func (l *cappedPathLease) FilesAt(ctx context.Context, reads Reads, paths ...string) ([]File, error) {
	l.atCalls = append(l.atCalls, paths...)
	all, err := l.lease.Files(ctx, reads)
	if err != nil && !errors.Is(err, ErrInventoryPartial) {
		return nil, err
	}
	return SelectFiles(all, paths), nil
}

// TestLoadPathUsesFilesAtEvenAfterFullListing verifies that Source.LoadPath
// always uses PathInventory.FilesAt when implemented, even after a full listing
// has already loaded a partial inventory capped at Source.MaxFiles.
func TestLoadPathUsesFilesAtEvenAfterFullListing(t *testing.T) {
	const capN = 3
	data := map[string]string{}
	for _, dir := range []string{"a", "b", "c"} {
		for i := range capN {
			data[fmt.Sprintf("%s/%02d.py", dir, i)] = fmt.Sprintf("def fn_%s_%d(): pass\n", dir, i)
		}
	}
	target := "c/02.py"

	run := func(fullFirst bool) ([]string, bool) {
		v := &cappedPathLease{lease: fixture(data), maxFiles: capN}
		c, p := NewCacheWithBudget(nil), &countedParser{}
		defer c.Close()
		src := NewSourceWithBudget(c, v, p, c.memory.external)
		src.MaxFiles = capN
		defer src.Close()

		if fullFirst {
			full, err := src.Load(t.Context(), []string{"files"})
			if err != nil {
				t.Fatalf("Load(files): %v", err)
			}
			if len(full.Tables["files"]) != capN {
				t.Fatalf("Load(files) returned %d rows, want %d", len(full.Tables["files"]), capN)
			}
		}

		snap, err := src.LoadPath(t.Context(), []string{"files", "definitions"}, target)
		if err != nil {
			t.Fatalf("LoadPath(%q) (fullFirst=%v): %v", target, fullFirst, err)
		}
		if !slices.Contains(v.atCalls, target) {
			t.Fatalf("LoadPath(%q) (fullFirst=%v) did not call FilesAt; calls=%v", target, fullFirst, v.atCalls)
		}
		var paths []string
		for _, row := range snap.Tables["files"] {
			paths = append(paths, row[0].(string))
		}
		complete := false
		for _, row := range snap.Tables["coverage"] {
			if row[0] == "" && row[1] == "files" {
				complete = row[2] == int64(1)
			}
		}
		return paths, complete
	}

	pathsBefore, completeBefore := run(false)
	pathsAfter, completeAfter := run(true)
	if !slices.Equal(pathsBefore, []string{target}) || !completeBefore {
		t.Fatalf("before full listing: paths=%v complete=%v", pathsBefore, completeBefore)
	}
	if !slices.Equal(pathsAfter, pathsBefore) || completeAfter != completeBefore {
		t.Fatalf("after full listing: paths=%v complete=%v, want %v %v", pathsAfter, completeAfter, pathsBefore, completeBefore)
	}
}

// The file cap bounds one listing. It never counts the paths and prefixes
// asked for, which would let earlier queries refuse a later one.
func TestSourceFileCapBoundsOneListing(t *testing.T) {
	v := fixture(map[string]string{"a.py": "one", "b.py": "two", "c.py": "three"})
	c, p := NewCacheWithBudget(nil), &countedParser{}
	defer c.Close()
	src := NewSourceWithBudget(c, &cappedPrefixLease{cappedPathLease: &cappedPathLease{lease: v}}, p, c.memory.external)
	src.MaxFiles = 2
	defer src.Close()
	if _, err := src.Load(t.Context(), []string{"files"}); !errors.Is(err, ErrLimit) {
		t.Fatalf("three files under a cap of two: err=%v, want ErrLimit", err)
	}
	for name := range v.data {
		_, err := src.LoadPath(t.Context(), []string{"files"}, name)
		testutil.FailErr(t, "load path "+name, err)
		_, err = src.LoadPrefix(t.Context(), []string{"definitions"}, name)
		testutil.FailErr(t, "load prefix "+name, err)
	}
}

type cappedPrefixLease struct {
	*cappedPathLease
	underCalls []string
}

func (l *cappedPrefixLease) FilesUnder(ctx context.Context, reads Reads, prefix string) ([]File, error) {
	l.underCalls = append(l.underCalls, prefix)
	all, err := l.lease.Files(ctx, reads)
	if err != nil && !errors.Is(err, ErrInventoryPartial) {
		return nil, err
	}
	slices.SortFunc(all, func(a, b File) int {
		if a.Path < b.Path {
			return -1
		}
		if a.Path > b.Path {
			return 1
		}
		return 0
	})
	var matched []File
	for _, f := range all {
		if matchesPrefixASCII(f.Path, prefix) {
			matched = append(matched, f)
		}
	}
	if l.maxFiles > 0 && len(matched) > l.maxFiles {
		return matched[:l.maxFiles], ErrInventoryPartial
	}
	return matched, err
}

func matchesPrefixASCII(p, prefix string) bool {
	if len(p) < len(prefix) {
		return false
	}
	for i := range len(prefix) {
		a, b := p[i], prefix[i]
		if 'A' <= a && a <= 'Z' {
			a += 'a' - 'A'
		}
		if 'A' <= b && b <= 'Z' {
			b += 'a' - 'A'
		}
		if a != b {
			return false
		}
	}
	return true
}

// TestLoadPrefixUsesFilesUnderBeforeAndAfterFullListing verifies that
// Source.LoadPrefix uses PrefixInventory.FilesUnder when implemented, returning
// all files under a prefix past the whole-root file cap both before and after a
// full listing, and marking the prefix partial only when more than MaxFiles
// match the prefix.
func TestLoadPrefixUsesFilesUnderBeforeAndAfterFullListing(t *testing.T) {
	const capN = 3
	data := map[string]string{}
	for _, dir := range []string{"a", "b", "c"} {
		for i := range capN {
			data[fmt.Sprintf("%s/%02d.py", dir, i)] = fmt.Sprintf("def fn_%s_%d(): pass\n", dir, i)
		}
	}

	run := func(fullFirst bool, extra map[string]string) ([]string, bool) {
		merged := map[string]string{}
		for k, v := range data {
			merged[k] = v
		}
		for k, v := range extra {
			merged[k] = v
		}
		v := &cappedPrefixLease{cappedPathLease: &cappedPathLease{lease: fixture(merged), maxFiles: capN}}
		c, p := NewCacheWithBudget(nil), &countedParser{}
		defer c.Close()
		src := NewSourceWithBudget(c, v, p, c.memory.external)
		src.MaxFiles = capN
		defer src.Close()

		if fullFirst {
			full, err := src.Load(t.Context(), []string{"files"})
			if err != nil {
				t.Fatalf("Load(files): %v", err)
			}
			if len(full.Tables["files"]) != capN {
				t.Fatalf("Load(files) returned %d rows, want %d", len(full.Tables["files"]), capN)
			}
		}

		snap, err := src.LoadPrefix(t.Context(), []string{"definitions"}, "c/")
		if err != nil {
			t.Fatalf("LoadPrefix(c/) (fullFirst=%v): %v", fullFirst, err)
		}
		if !slices.Contains(v.underCalls, "c/") {
			t.Fatalf("LoadPrefix(c/) did not call FilesUnder; calls=%v", v.underCalls)
		}
		seen := map[string]bool{}
		for _, row := range snap.Tables["coverage"] {
			if p, _ := row[0].(string); p != "" {
				seen[p] = true
			}
		}
		var paths []string
		for p := range seen {
			paths = append(paths, p)
		}
		slices.Sort(paths)
		complete := true
		for _, row := range snap.Tables["coverage"] {
			if row[0] == "" && row[1] == "files" && row[2] != int64(1) {
				complete = false
			}
		}
		return paths, complete
	}

	wantPaths := []string{"c/00.py", "c/01.py", "c/02.py"}
	pathsBefore, completeBefore := run(false, nil)
	pathsAfter, completeAfter := run(true, nil)
	if !slices.Equal(pathsBefore, wantPaths) || !completeBefore {
		t.Fatalf("before full listing: paths=%v complete=%v, want %v true", pathsBefore, completeBefore, wantPaths)
	}
	if !slices.Equal(pathsAfter, pathsBefore) || completeAfter != completeBefore {
		t.Fatalf("after full listing: paths=%v complete=%v, want %v %v", pathsAfter, completeAfter, pathsBefore, completeBefore)
	}

	// N+1 matching files under c/ makes the prefix inventory partial.
	overPaths, overComplete := run(false, map[string]string{"c/03.py": "def fn_c_3(): pass\n"})
	if len(overPaths) != capN || overComplete {
		t.Fatalf("N+1 matching files: paths=%v complete=%v, want len %d and complete=false", overPaths, overComplete, capN)
	}
}

// A path and a prefix spelled the same are different questions.
func TestPrefixIsNotAnsweredFromTheSamePath(t *testing.T) {
	v := &cappedPrefixLease{cappedPathLease: &cappedPathLease{lease: fixture(map[string]string{"a.py": "one", "a.py.bak": "two"})}}
	c, p := NewCacheWithBudget(nil), &countedParser{}
	defer c.Close()
	src := NewSourceWithBudget(c, v, p, c.memory.external)
	defer src.Close()
	for range 2 {
		_, err := src.LoadPath(t.Context(), []string{"definitions"}, "a.py")
		testutil.FailErr(t, "load path", err)
		snap, err := src.LoadPrefix(t.Context(), []string{"definitions"}, "a.py")
		testutil.FailErr(t, "load prefix", err)
		covered := map[any]bool{}
		for _, row := range snap.Tables["coverage"] {
			covered[row[0]] = true
		}
		if !covered["a.py"] || !covered["a.py.bak"] {
			t.Fatalf("prefix covers %v, want both files", covered)
		}
	}
}
