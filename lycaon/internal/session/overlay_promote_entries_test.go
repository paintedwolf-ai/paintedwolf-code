package session

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
)

func TestCheckpointManifestChangedEntriesPreservesKindsAndFilter(t *testing.T) {
	manifest := checkpoint.Manifest{
		Entries: []checkpoint.ManifestEntry{
			{
				Path: layeredfs.QualifiedPath{RootID: "primary", Rel: "a"},
				Kind: layeredfs.EntryDirectory,
			},
			{
				Path: layeredfs.QualifiedPath{RootID: "primary", Rel: "a/b"},
				Kind: layeredfs.EntryDirectory,
			},
			{
				Path: layeredfs.QualifiedPath{RootID: "primary", Rel: "a/b/c.txt"},
				Kind: layeredfs.EntryRegular,
			},
			{
				Path: layeredfs.QualifiedPath{RootID: "primary", Rel: "e"},
				Kind: layeredfs.EntryDirectory,
			},
			{
				Path: layeredfs.QualifiedPath{RootID: "primary", Rel: "link"},
				Kind: layeredfs.EntrySymlink,
			},
			{
				Path:    layeredfs.QualifiedPath{RootID: "primary", Rel: "removed.go"},
				Kind:    layeredfs.EntryAbsent,
				Deleted: true,
				Base:    layeredfs.BaseCapture{Kind: layeredfs.EntryRegular},
			},
			{
				Path:    layeredfs.QualifiedPath{RootID: "primary", Rel: "removed_dir"},
				Kind:    layeredfs.EntryAbsent,
				Deleted: true,
				Base:    layeredfs.BaseCapture{Kind: layeredfs.EntryDirectory},
			},
			{
				// Engine-internal path must be filtered out identically to checkpointManifestChangedPaths.
				Path: layeredfs.QualifiedPath{RootID: "primary", Rel: ".paintedwolf/internal.json"},
				Kind: layeredfs.EntryRegular,
			},
		},
	}

	gotEntries := checkpointManifestChangedEntries(manifest, nil)
	wantEntries := []workercompletion.ChangedEntry{
		{Path: "a", Kind: workercompletion.ChangedEntryKindDirectory, Deleted: false},
		{Path: "a/b", Kind: workercompletion.ChangedEntryKindDirectory, Deleted: false},
		{Path: "a/b/c.txt", Kind: workercompletion.ChangedEntryKindFile, Deleted: false},
		{Path: "e", Kind: workercompletion.ChangedEntryKindDirectory, Deleted: false},
		{Path: "link", Kind: workercompletion.ChangedEntryKindSymlink, Deleted: false},
		{Path: "removed.go", Kind: workercompletion.ChangedEntryKindFile, Deleted: true},
		{Path: "removed_dir", Kind: workercompletion.ChangedEntryKindDirectory, Deleted: true},
	}
	if !reflect.DeepEqual(gotEntries, wantEntries) {
		t.Fatalf("checkpointManifestChangedEntries =\n%+v\nwant:\n%+v", gotEntries, wantEntries)
	}

	gotPaths := checkpointManifestChangedPaths(manifest, nil)
	if len(gotPaths) != len(gotEntries) {
		t.Fatalf("path count %d != entry count %d", len(gotPaths), len(gotEntries))
	}
	for i := range gotPaths {
		if gotPaths[i] != gotEntries[i].Path {
			t.Fatalf("path[%d] = %q != entry[%d].Path = %q", i, gotPaths[i], i, gotEntries[i].Path)
		}
	}

	summary := workercompletion.SummarizeChangedEntries(gotEntries, nil)
	// Files: a/b/c.txt, link, removed.go (3, 1 deleted).
	// Directories without changed descendants: e, removed_dir (2).
	if summary.Files != 3 || summary.Deleted != 1 || summary.Directories != 2 {
		t.Fatalf("summary = %+v, want Files=3 Deleted=1 Directories=2", summary)
	}
}
