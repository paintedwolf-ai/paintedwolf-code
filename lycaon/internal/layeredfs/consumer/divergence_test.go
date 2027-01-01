package consumer_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/consumer"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPrivateCreateDeleteRenameAndDirectoryReplacement(t *testing.T) {
	tmp := t.TempDir()
	srcCode := filepath.Join(tmp, "source", "code")
	for rel, content := range map[string]string{
		"pkg/api/keep.go":     "package api\n",
		"pkg/api/old_name.go": "package api\n// renamed\n",
		"pkg/api/legacy.go":   "package api\n// legacy\n",
		"pkg/sub/child.go":    "package sub\n",
	} {
		path := filepath.Join(srcCode, rel)
		testutil.FailErr(t, "mkdir for "+rel, os.MkdirAll(filepath.Dir(path), 0o755))
		testutil.FailErr(t, "seed "+rel, os.WriteFile(path, []byte(content), 0o644))
	}

	baseLink := layeredfs.QualifiedPath{RootID: "code", Rel: "pkg/api/old-link"}
	testutil.FailErr(t, "seed link", os.Symlink("keep.go", filepath.Join(srcCode, baseLink.Rel)))
	roots := []layeredfs.RootSpec{{ID: "code", Label: "code", TrunkPath: srcCode, IsPrimary: true}}
	core, err := layeredfs.New(layeredfs.Config{
		ViewID: "view-mutations", BackingDir: filepath.Join(tmp, "backing"), Roots: roots,
	})
	if err != nil {
		t.Fatalf("layeredfs.New: %v", err)
	}
	t.Cleanup(func() { _ = core.ReleaseView() })

	if _, err := core.WriteFile(layeredfs.QualifiedPath{RootID: "code", Rel: "pkg/api/new.go"}, []byte("package api\n// MATCH_TOKEN created\n"), 0o644); err != nil {
		t.Fatalf("WriteFile new.go: %v", err)
	}
	if err := core.Unlink(layeredfs.QualifiedPath{RootID: "code", Rel: "pkg/api/legacy.go"}, false); err != nil {
		t.Fatalf("Unlink legacy.go: %v", err)
	}
	if err := core.Rename(
		layeredfs.QualifiedPath{RootID: "code", Rel: "pkg/api/old_name.go"},
		layeredfs.QualifiedPath{RootID: "code", Rel: "pkg/api/renamed.go"},
	); err != nil {
		t.Fatalf("Rename old_name.go -> renamed.go: %v", err)
	}
	if err := core.Unlink(layeredfs.QualifiedPath{RootID: "code", Rel: "pkg/sub/child.go"}, false); err != nil {
		t.Fatalf("Unlink pkg/sub/child.go: %v", err)
	}
	if err := core.Unlink(layeredfs.QualifiedPath{RootID: "code", Rel: "pkg/sub"}, true); err != nil {
		t.Fatalf("Unlink dir pkg/sub: %v", err)
	}
	if _, err := core.WriteFile(layeredfs.QualifiedPath{RootID: "code", Rel: "pkg/sub"}, []byte("replaced directory with file MATCH_TOKEN\n"), 0o644); err != nil {
		t.Fatalf("WriteFile pkg/sub: %v", err)
	}

	eng := consumer.NewEngine(&adapter.PreparedView{ViewID: "view-mutations", Core: core}, nil)

	testutil.FailErr(t, "remove original link", core.Unlink(baseLink, false))
	temp := layeredfs.QualifiedPath{RootID: "code", Rel: "pkg/api/temp-link"}
	if _, err := core.Symlink("new.go", temp); err != nil {
		t.Fatalf("create temporary link: %v", err)
	}
	if err := core.Unlink(temp, false); err != nil {
		t.Fatalf("unlink temporary link: %v", err)
	}
	changes, err := eng.DivergenceChanges()
	if err != nil {
		t.Fatalf("inspect changes: %v", err)
	}
	byPath := make(map[string]layeredfs.PathChange)
	for _, ch := range changes {
		byPath[ch.Path.Rel] = ch
	}
	if link, found := byPath[temp.Rel]; found {
		t.Fatalf("temporary link reported: %+v", link)
	}
	if link := byPath[baseLink.Rel]; !link.Deleted || link.Kind != layeredfs.EntrySymlink {
		t.Fatalf("deleted link lost its kind: %+v", link)
	}
	old := byPath["pkg/api/old_name.go"]
	moved := byPath["pkg/api/renamed.go"]
	if !old.Deleted || old.Kind != layeredfs.EntryRegular || moved.PreviousPath == nil || *moved.PreviousPath != old.Path || moved.Deleted || moved.Kind != layeredfs.EntryRegular {
		t.Fatalf("rename observations: %+v -> %+v", old, moved)
	}
	if created := byPath["pkg/api/new.go"]; !created.Added || created.Deleted {
		t.Fatalf("created file reported as %+v", created)
	}
	if file := byPath["pkg/sub"]; file.Deleted || file.Kind != layeredfs.EntryRegular {
		t.Fatalf("folder replaced by a file reported as %+v", file)
	}
	if child := byPath["pkg/sub/child.go"]; !child.Deleted {
		t.Fatalf("child of the replaced folder reported as %+v", child)
	}
}

// branchWriter makes one change to a worker's branch.
type branchWriter struct {
	write   func(rel, text string) error
	remove  func(rel string, dir bool) error
	rename  func(from, to string) error
	symlink func(target, rel string) error
}

func journalWriter(core *layeredfs.Core) branchWriter {
	at := func(rel string) layeredfs.QualifiedPath { return layeredfs.QualifiedPath{RootID: "code", Rel: rel} }
	return branchWriter{
		write:   func(rel, text string) error { _, err := core.WriteFile(at(rel), []byte(text), 0o644); return err },
		remove:  func(rel string, dir bool) error { return core.Unlink(at(rel), dir) },
		rename:  func(from, to string) error { return core.Rename(at(from), at(to)) },
		symlink: func(target, rel string) error { _, err := core.Symlink(target, at(rel)); return err },
	}
}

func diskWriter(dir string) branchWriter {
	at := func(rel string) string { return filepath.Join(dir, filepath.FromSlash(rel)) }
	return branchWriter{
		write:   func(rel, text string) error { return os.WriteFile(at(rel), []byte(text), 0o644) },
		remove:  func(rel string, _ bool) error { return os.Remove(at(rel)) },
		rename:  func(from, to string) error { return os.Rename(at(from), at(to)) },
		symlink: func(target, rel string) error { return os.Symlink(target, at(rel)) },
	}
}

// Whoever reads a branch's changes gets the same answer from a mounted view's
// journal and from a comparison of a copied tree.
func TestJournalAndCopiedTreeReportTheSameChanges(t *testing.T) {
	source := filepath.Join(t.TempDir(), "code")
	for rel, content := range map[string]string{
		"keep.go": "keep\n", "edit.go": "before\n", "old_name.go": "renamed\n", "legacy.go": "legacy\n", "sub/child.go": "child\n",
	} {
		path := filepath.Join(source, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir for "+rel, os.MkdirAll(filepath.Dir(path), 0o755))
		testutil.FailErr(t, "seed "+rel, os.WriteFile(path, []byte(content), 0o644))
	}
	testutil.FailErr(t, "seed link", os.Symlink("keep.go", filepath.Join(source, "old-link")))

	change := func(w branchWriter) {
		testutil.FailErr(t, "create a file", w.write("new.go", "new\n"))
		testutil.FailErr(t, "change a file", w.write("edit.go", "after\n"))
		testutil.FailErr(t, "remove a file", w.remove("legacy.go", false))
		testutil.FailErr(t, "rename a file", w.rename("old_name.go", "renamed.go"))
		testutil.FailErr(t, "empty a folder", w.remove("sub/child.go", false))
		testutil.FailErr(t, "remove a folder", w.remove("sub", true))
		testutil.FailErr(t, "put a file in the folder's place", w.write("sub", "file\n"))
		testutil.FailErr(t, "remove a link", w.remove("old-link", false))
		testutil.FailErr(t, "create a link", w.symlink("new.go", "new-link"))
		testutil.FailErr(t, "create a temporary link", w.symlink("new.go", "temp-link"))
		testutil.FailErr(t, "remove the temporary link", w.remove("temp-link", false))
	}
	type seen struct {
		path, change string
		kind         layeredfs.EntryKind
	}
	reported := func(changes []layeredfs.PathChange) (out []seen) {
		for _, ch := range changes {
			change := "modified"
			switch {
			case ch.Kind == layeredfs.EntryDirectory:
				continue
			case ch.Deleted:
				change = "deleted"
			case ch.Added || ch.PreviousPath != nil:
				change = "created"
			}
			out = append(out, seen{ch.Path.Rel, change, ch.Kind})
		}
		return out
	}

	core, err := layeredfs.New(layeredfs.Config{
		ViewID: "view-journal", BackingDir: filepath.Join(t.TempDir(), "backing"),
		Roots: []layeredfs.RootSpec{{ID: "code", Label: "code", TrunkPath: source, IsPrimary: true}},
	})
	testutil.FailErr(t, "open the journal view", err)
	t.Cleanup(func() { _ = core.ReleaseView() })
	change(journalWriter(core))
	journal, err := consumer.NewEngine(&adapter.PreparedView{ViewID: "view-journal", Core: core}, nil).DivergenceChanges()
	testutil.FailErr(t, "read the journal's changes", err)

	copied := adapter.NewEagerCopyAdapter()
	view, err := copied.Prepare(t.Context(), adapter.PrepareRequest{
		ViewID: "view-copied", RuntimeDir: t.TempDir(),
		Grants: []adapter.RootGrant{{RootID: "code", Label: "code", SourcePath: source, IsPrimary: true}},
	})
	testutil.FailErr(t, "copy the tree", err)
	t.Cleanup(func() { _, _ = copied.Release(context.WithoutCancel(t.Context()), view.ViewID) })
	change(diskWriter(view.Roots[0].WorkspacePath))
	tree, _, err := copied.ChangedEntries(t.Context(), view.ViewID)
	testutil.FailErr(t, "compare the copied tree", err)

	if fromJournal, fromTree := reported(journal), reported(tree); len(fromJournal) == 0 || !slices.Equal(fromJournal, fromTree) {
		t.Fatalf("journal reports %+v\ncopied tree reports %+v", fromJournal, fromTree)
	}
}
