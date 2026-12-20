package graph

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
)

type cappedPathLease struct {
	*lease
	maxFiles int
	atCalls  []string
}

func (l *cappedPathLease) Files(ctx context.Context) ([]File, error) {
	all, err := l.lease.Files(ctx)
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

func (l *cappedPathLease) FilesAt(ctx context.Context, path string) ([]File, error) {
	l.atCalls = append(l.atCalls, path)
	all, err := l.lease.Files(ctx)
	if err != nil && !errors.Is(err, ErrInventoryPartial) {
		return nil, err
	}
	for _, f := range all {
		if f.Path == path {
			return []File{f}, nil
		}
	}
	return nil, nil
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

// TestSourceFileCapEnforcesListAndPathLimits verifies that Source.MaxFiles
// controls both full-inventory admission and the path subset cache cap.
func TestSourceFileCapEnforcesListAndPathLimits(t *testing.T) {
	v := fixture(map[string]string{
		"a.py": "one",
		"b.py": "two",
		"c.py": "three",
	})
	c, p := NewCacheWithBudget(nil), &countedParser{}
	defer c.Close()

	src := NewSourceWithBudget(c, v, p, c.memory.external)
	src.MaxFiles = 2
	defer src.Close()
	if _, err := src.Load(t.Context(), []string{"files"}); !errors.Is(err, ErrLimit) {
		t.Fatalf("Load(files) with 3 files and MaxFiles=2: err=%v, want ErrLimit", err)
	}

	pathSrc := NewSourceWithBudget(c, &limitedLease{lease: v}, p, c.memory.external)
	pathSrc.MaxFiles = 2
	defer pathSrc.Close()
	for _, name := range []string{"a.py", "b.py"} {
		if _, err := pathSrc.LoadPath(t.Context(), []string{"files"}, name); err != nil {
			t.Fatalf("LoadPath(%q): %v", name, err)
		}
	}
	if _, err := pathSrc.LoadPath(t.Context(), []string{"files"}, "c.py"); !errors.Is(err, ErrLimit) {
		t.Fatalf("LoadPath(c.py) past MaxFiles=2: err=%v, want ErrLimit", err)
	}
}
