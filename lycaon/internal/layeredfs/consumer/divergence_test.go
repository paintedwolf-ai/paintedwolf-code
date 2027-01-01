package consumer_test

import (
	"os"
	"path/filepath"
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
