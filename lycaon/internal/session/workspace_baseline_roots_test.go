package session

// Workspace baselines key every root the same way: snapshots, promotion
// manifests and the overlay tree agree across roots and across the legacy
// manifest format.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

// An in-flight task whose baseline manifest was written in the legacy
// display-keyed format promotes the same paths as the current format.
func TestInspectOverlayChangesReadsLegacyManifests(t *testing.T) {
	primary, secondary, branch := t.TempDir(), t.TempDir(), t.TempDir()
	roots := []projectroot.RootRef{
		{ID: "p", Label: "app", Path: primary, IsPrimary: true},
		{ID: "s", Label: "shared", Path: secondary},
	}
	branchDirs := map[string]string{}
	for _, root := range roots {
		dir, err := projectroot.BranchDirForID(root.ID)
		testutil.FailErr(t, "branch dir", err)
		branchDirs[root.ID] = dir
		testutil.FailErr(t, "mkdir branch root", os.MkdirAll(filepath.Join(branch, dir), 0o750))
	}
	testutil.FailErr(t, "seed primary", os.WriteFile(filepath.Join(branch, branchDirs["p"], "keep.txt"), []byte("keep\n"), 0o600))
	testutil.FailErr(t, "seed secondary", os.WriteFile(filepath.Join(branch, branchDirs["s"], "same.txt"), []byte("same\n"), 0o600))

	root := t.TempDir()
	store := workspacebaseline.New(nil, sourceblob.New(filepath.Join(root, "source-content")), filepath.Join(root, "manifests"))
	ref, err := store.Capture(t.Context(), "job", workspacebaseline.Branch(roots, branch))
	testutil.FailErr(t, "capture baseline", err)
	current, err := workspacebaseline.Open(t.Context(), ref, workspacebaseline.ContentStore(ref))
	testutil.FailErr(t, "open baseline", err)

	legacyPath := filepath.Join(root, "manifests", "legacy.db")
	database, err := sql.Open("sqlite", legacyPath)
	testutil.FailErr(t, "open legacy fixture", err)
	_, err = database.ExecContext(t.Context(), `CREATE TABLE manifest(version INTEGER PRIMARY KEY CHECK(version=1)) STRICT;
 CREATE TABLE files(path TEXT PRIMARY KEY, size INTEGER NOT NULL, mtime_ns INTEGER NOT NULL, sha256 TEXT NOT NULL, opaque INTEGER NOT NULL, mode INTEGER NOT NULL, link_target TEXT NOT NULL, deleted INTEGER NOT NULL) STRICT, WITHOUT ROWID;
 INSERT INTO manifest VALUES(1);`)
	testutil.FailErr(t, "create legacy fixture", err)
	err = current.EachIdentity(t.Context(), roots, func(entry workspacebaseline.Entry) error {
		_, err := database.ExecContext(t.Context(), "INSERT INTO files(path,size,mtime_ns,sha256,opaque,mode,link_target,deleted) VALUES (?,?,?,?,?,?,?,?)",
			entry.Path, entry.File.Size, entry.File.MtimeNano, entry.File.SHA256, !entry.File.HasContent(), entry.File.Mode, entry.File.LinkTarget, entry.File.Deleted)
		return err
	})
	testutil.FailErr(t, "fill legacy fixture", err)
	testutil.FailErr(t, "close legacy fixture", database.Close())
	testutil.FailErr(t, "close baseline", current.Close())

	// The worker edits the primary file, rewrites the shared file, and adds a
	// new shared file.
	testutil.FailErr(t, "edit primary", os.WriteFile(filepath.Join(branch, branchDirs["p"], "keep.txt"), []byte("changed\n"), 0o600))
	testutil.FailErr(t, "rewrite shared", os.WriteFile(filepath.Join(branch, branchDirs["s"], "same.txt"), []byte("changed\n"), 0o600))
	testutil.FailErr(t, "add shared", os.WriteFile(filepath.Join(branch, branchDirs["s"], "made.txt"), []byte("made\n"), 0o600))

	meta := workspace.JobMeta{SnapshotComplete: true}
	for _, root := range roots {
		meta.Roots = append(meta.Roots, workspace.JobMetaRoot{ID: root.ID, Label: root.Label, Path: root.Path, IsPrimary: root.IsPrimary})
	}
	testutil.FailErr(t, "record branch", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(branch), meta))
	folders := api.WorkerFolders{WorkspaceStateRoot: root, WorkspaceRoot: branch}
	currentTask := &api.WorkerTask{WorkerFolders: folders}
	currentTask.WorkspaceBaselinePath = ref
	legacyTask := &api.WorkerTask{WorkerFolders: folders}
	legacyTask.WorkspaceBaselinePath = legacyPath
	want, err := InspectOverlayChanges(t.Context(), currentTask, roots, "")
	testutil.FailErr(t, "inspect current baseline", err)
	got, err := InspectOverlayChanges(t.Context(), legacyTask, roots, "")
	testutil.FailErr(t, "inspect legacy baseline", err)
	if !slices.Equal(got, want) {
		t.Fatalf("legacy promotion paths = %v, want %v", got, want)
	}
	if !slices.Equal(got, []string{"@shared/made.txt", "@shared/same.txt", "keep.txt"}) {
		t.Fatalf("promotion paths = %v", got)
	}
}

func TestOverlayTreeReadsThePathsPromotionConsiders(t *testing.T) {
	data := t.TempDir()
	branch := filepath.Join(data, "branch")
	testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Join(branch, ".paintedwolf"), 0o755))
	testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(branch, "main.go"), []byte("old\n"), 0o644))
	blobs := sourceblob.New(filepath.Join(data, "source-content"))
	store := workspacebaseline.New(nil, blobs, filepath.Join(data, "manifests"))
	manifest, err := store.Capture(context.Background(), "job", workspacebaseline.Branch([]projectroot.RootRef{{ID: "root", Path: branch, IsPrimary: true}}, branch))
	testutil.FailErr(t, "capture", err)

	testutil.FailErr(t, "gen", os.WriteFile(filepath.Join(branch, "gen.txt"), []byte("gen\n"), 0o644))
	testutil.FailErr(t, "metadata", os.WriteFile(filepath.Join(branch, ".paintedwolf", "approvals.yaml"), []byte("rules: []\n"), 0o644))
	testbaseline.RecordBranch(t, "root", "/project", branch)
	tree := tools.SourceTree{BaselinePath: manifest, BranchRoot: branch, Roots: []projectroot.RootRef{{ID: "root", Path: "/project", IsPrimary: true}}}

	changes, err := OverlayTree{StateRoot: data}.TreeChanges(t.Context(), tree)
	testutil.FailErr(t, "tree changes", err)
	if fmt.Sprint(changes) != fmt.Sprint([]workspacebaseline.Change{{RootID: "root", ScopeRel: "gen.txt", Path: "gen.txt", Kind: workspacebaseline.ChangeCreated}}) {
		t.Fatalf("changes = %+v, want gen.txt alone", changes)
	}
	compared, err := OverlayTree{StateRoot: data}.TreePathChange(t.Context(), tree, "gen.txt")
	testutil.FailErr(t, "path change", err)
	if compared.Kind != workspacebaseline.ChangeCreated || compared.After != "gen\n" {
		t.Fatalf("compared = %+v", compared)
	}
	omitted, err := OverlayTree{StateRoot: data}.TreePathChange(t.Context(), tree, ".paintedwolf/approvals.yaml")
	testutil.FailErr(t, "omitted path", err)
	if omitted.Kind != "" {
		t.Fatalf("omitted = %+v, want host metadata to read as unchanged", omitted)
	}
}

func TestOverlayTreeNamesMovesWithUnchangedContent(t *testing.T) {
	data := t.TempDir()
	branch := filepath.Join(data, "branch")
	testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Join(branch, "a"), 0o755))
	testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(branch, "a", "x.go"), []byte("x\n"), 0o644))
	testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(branch, "a", "y.go"), []byte("y\n"), 0o644))
	blobs := sourceblob.New(filepath.Join(data, "source-content"))
	store := workspacebaseline.New(nil, blobs, filepath.Join(data, "manifests"))
	manifest, err := store.Capture(context.Background(), "job", workspacebaseline.Branch([]projectroot.RootRef{{ID: "root", Path: branch, IsPrimary: true}}, branch))
	testutil.FailErr(t, "capture", err)
	testutil.FailErr(t, "move", os.Rename(filepath.Join(branch, "a"), filepath.Join(branch, "b")))
	testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(branch, "b", "y.go"), []byte("z\n"), 0o644))
	same := workspacebaseline.PathMove{From: "a/x.go", To: "b/x.go"}
	edited := workspacebaseline.PathMove{From: "a/y.go", To: "b/y.go"}
	testbaseline.RecordBranch(t, "root", "/project", branch)
	tree := tools.SourceTree{BaselinePath: manifest, BranchRoot: branch, Roots: []projectroot.RootRef{{ID: "root", Path: "/project", IsPrimary: true}}}
	unchanged, err := OverlayTree{StateRoot: data}.TreeMovesUnchanged(t.Context(), tree, []workspacebaseline.PathMove{same, edited})
	testutil.FailErr(t, "moves", err)
	if len(unchanged) != 1 || !unchanged[same] {
		t.Fatalf("unchanged = %+v, want only the file that kept its bytes", unchanged)
	}
	if _, err := (OverlayTree{StateRoot: data}).TreeMovesUnchanged(t.Context(), tools.SourceTree{BranchRoot: branch}, []workspacebaseline.PathMove{same}); err == nil {
		t.Fatal("moves with no baseline succeeded")
	}
}

func TestOverlayTreeReportsAMissingBranch(t *testing.T) {
	data := t.TempDir()
	branch := filepath.Join(data, "branch")
	testutil.FailErr(t, "mkdir", os.MkdirAll(branch, 0o755))
	store := workspacebaseline.New(nil, sourceblob.New(filepath.Join(data, "source-content")), filepath.Join(data, "manifests"))
	manifest, err := store.Capture(t.Context(), "job", workspacebaseline.Branch([]projectroot.RootRef{{ID: "root", Path: branch, IsPrimary: true}}, branch))
	testutil.FailErr(t, "capture", err)
	tree := tools.SourceTree{BaselinePath: manifest, BranchRoot: filepath.Join(data, "reclaimed")}
	if _, err := (OverlayTree{StateRoot: data}).TreeChanges(t.Context(), tree); err == nil {
		t.Fatal("comparing a reclaimed branch succeeded")
	}
}

func TestOverlayTreeReportsAnUnusableBaseline(t *testing.T) {
	data := t.TempDir()
	branch := filepath.Join(data, "branch")
	testutil.FailErr(t, "create worker tree", os.Mkdir(branch, 0o700))
	testbaseline.RecordBranch(t, "root", "/project", branch)
	tree := tools.SourceTree{BranchRoot: branch, Roots: []projectroot.RootRef{{ID: "root", Path: "/project", IsPrimary: true}}}
	if _, err := (OverlayTree{StateRoot: data}).TreeChanges(t.Context(), tree); err == nil {
		t.Fatal("tree changes with no baseline succeeded")
	}
	if _, err := (OverlayTree{StateRoot: data}).TreePathChange(t.Context(), tree, "main.go"); err == nil {
		t.Fatal("path change with no baseline succeeded")
	}
}

func TestCheckpointManifestChangedEntriesPreservesKindsAndFilter(t *testing.T) {
	manifest := checkpoint.Manifest{
		Entries: []checkpoint.ManifestEntry{
			{Path: layeredfs.QualifiedPath{RootID: "primary", Rel: "a"}, Kind: layeredfs.EntryDirectory},
			{Path: layeredfs.QualifiedPath{RootID: "primary", Rel: "a/b"}, Kind: layeredfs.EntryDirectory},
			{Path: layeredfs.QualifiedPath{RootID: "primary", Rel: "a/b/c.txt"}, Kind: layeredfs.EntryRegular},
			{Path: layeredfs.QualifiedPath{RootID: "primary", Rel: "e"}, Kind: layeredfs.EntryDirectory},
			{Path: layeredfs.QualifiedPath{RootID: "primary", Rel: "link"}, Kind: layeredfs.EntrySymlink},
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
			{Path: layeredfs.QualifiedPath{RootID: "primary", Rel: ".paintedwolf/internal.json"}, Kind: layeredfs.EntryRegular},
		},
	}

	roots := []projectroot.RootRef{{ID: "primary", Label: "main", Path: t.TempDir(), IsPrimary: true}}
	changes, err := CheckpointResult(&api.WorkerTask{}, roots, nil, manifest).Changes(t.Context())
	testutil.FailErr(t, "inspect checkpoint", err)
	gotEntries, err := WorkerChangedEntries(changes.Entries)
	testutil.FailErr(t, "describe checkpoint", err)
	wantEntries := []workercompletion.ChangedEntry{
		{Path: "a", Kind: workercompletion.ChangedEntryKindDirectory},
		{Path: "a/b", Kind: workercompletion.ChangedEntryKindDirectory},
		{Path: "a/b/c.txt", Kind: workercompletion.ChangedEntryKindFile},
		{Path: "e", Kind: workercompletion.ChangedEntryKindDirectory},
		{Path: "link", Kind: workercompletion.ChangedEntryKindSymlink},
		{Path: "removed.go", Kind: workercompletion.ChangedEntryKindFile, Deleted: true},
		{Path: "removed_dir", Kind: workercompletion.ChangedEntryKindDirectory, Deleted: true},
	}
	if !reflect.DeepEqual(gotEntries, wantEntries) {
		t.Fatalf("checkpoint entries =\n%+v\nwant:\n%+v", gotEntries, wantEntries)
	}

	gotPaths := FilterOverlayPromoteCandidatePathsForRoots(changes.Roots, changes.Paths())
	if len(gotPaths) != len(gotEntries) {
		t.Fatalf("path count %d != entry count %d", len(gotPaths), len(gotEntries))
	}
	for i := range gotPaths {
		if gotPaths[i] != gotEntries[i].Path {
			t.Fatalf("path[%d] = %q != entry[%d].Path = %q", i, gotPaths[i], i, gotEntries[i].Path)
		}
	}

	proof, err := OverlaySourceProofForEntries(t.Context(), nil, &api.WorkerTask{}, gotEntries, nil, nil, nil, "", manifest.CheckpointID)
	if err != nil {
		t.Fatalf("assess checkpoint entries: %v", err)
	}
	if status, _, _ := workercompletion.SourceEvidenceView(proof); status != workercompletion.EvidenceStatusUnmet {
		t.Fatalf("unverified checkpoint evidence = %s", status)
	}
	summary := proof.Changed
	if summary == nil || summary.Files != 3 || summary.Deleted != 1 || summary.Directories != 2 {
		t.Fatalf("summary = %+v, want Files=3 Deleted=1 Directories=2", summary)
	}
	manifest.Entries = []checkpoint.ManifestEntry{{
		Path: layeredfs.QualifiedPath{RootID: "primary", Rel: "missing"}, Deleted: true,
		Kind: layeredfs.EntryAbsent, Base: layeredfs.BaseCapture{Kind: layeredfs.EntryAbsent},
	}}
	if _, err := workspace.InspectBranch(t.Context(), "", workspace.ReviewBranch, workspace.BranchEvidence{Checkpoint: &manifest, Roots: roots}); err == nil {
		t.Fatal("accepted a deletion with no recorded kind")
	}
}

func TestWorkerResultPublishedContentReadsEffectiveEndState(t *testing.T) {
	ctx := t.Context()
	branch := t.TempDir()
	storage := t.TempDir()
	blobs := sourceblob.New(filepath.Join(storage, "source-content"))
	store := workspacebaseline.New(nil, blobs, filepath.Join(storage, "manifests"))
	roots := []projectroot.RootRef{{ID: "root", Path: branch, IsPrimary: true}}

	writeFile := func(rel, body string) {
		t.Helper()
		full := filepath.Join(branch, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir "+rel, os.MkdirAll(filepath.Dir(full), 0o755))
		testutil.FailErr(t, "write "+rel, os.WriteFile(full, []byte(body), 0o644))
	}

	writeFile("item/nested/leaf.txt", "baseline-leaf")
	writeFile("keep.txt", "before")
	writeFile("untouched.txt", "same")

	baselinePath, err := store.Capture(ctx, "worker", workspacebaseline.Branch(roots, branch))
	testutil.FailErr(t, "capture baseline", err)

	testutil.FailErr(t, "remove item dir", os.RemoveAll(filepath.Join(branch, "item")))
	testutil.FailErr(t, "replace item with symlink", os.Symlink("target", filepath.Join(branch, "item")))
	writeFile("keep.txt", "after")
	writeFile("added.txt", "added")
	film := strings.Repeat("\x00film", checkpoint.MaxMergeBytes/4)
	writeFile("film.bin", film)

	capture, err := store.CaptureOverlay(ctx, "worker", baselinePath, roots, branch)
	testutil.FailErr(t, "capture overlay", err)

	result := &WorkerResult{
		task: &api.WorkerTask{
			WorkerFolders: api.WorkerFolders{WorkspaceOverlayPath: capture.Path, WorkspaceBaselinePath: baselinePath},
		},
		evidence: workspace.BranchEvidence{Roots: roots},
		capture:  true,
	}

	// Path below a replaced parent that existed in baseline is an explicit deletion.
	body, present, err := result.PublishedContent(ctx, "root", "item/nested/leaf.txt")
	testutil.FailErr(t, "published bytes for replaced descendant", err)
	if present || body.SHA256 != "" {
		t.Fatalf("replaced descendant: got (%q, %v), want (nil, false)", body.Body, present)
	}

	// Path not in the result returns an error.
	for _, missing := range []string{"untouched.txt", "unknown.txt", "item/never-existed.txt"} {
		if _, _, err := result.PublishedContent(ctx, "root", missing); err == nil {
			t.Errorf("PublishedContent(%q): expected error for absent path, got nil", missing)
		}
	}

	// Ordinary changed and added files return their published bytes.
	for rel, want := range map[string]string{"keep.txt": "after", "added.txt": "added"} {
		content, present, err := result.PublishedContent(ctx, "root", rel)
		testutil.FailErr(t, "published bytes for "+rel, err)
		if !present || string(content.Body) != want {
			t.Fatalf("PublishedContent(%q): got (%q, %v), want (%q, true)", rel, content.Body, present, want)
		}
	}

	// A large file is named by its digest, and its source still has every byte.
	large, present, err := result.PublishedContent(ctx, "root", "film.bin")
	testutil.FailErr(t, "published large file", err)
	if !present || !large.Large || large.Body != nil {
		t.Fatalf("large file: present %v, large %v, %d bytes held", present, large.Large, len(large.Body))
	}
	var copied bytes.Buffer
	testutil.FailErr(t, "copy large file", large.Source(&copied))
	if copied.String() != film {
		t.Fatalf("large file: copied %d other bytes", copied.Len())
	}

	// Non-regular replacement entry returns an error.
	if _, _, err := result.PublishedContent(ctx, "root", "item"); err == nil {
		t.Fatalf("PublishedContent(item): expected error for symlink entry, got nil")
	}
}

func TestWorkerResultPublishedContentIgnoresRawRowsBelowReplacedParent(t *testing.T) {
	ctx := t.Context()
	branch := t.TempDir()
	storage := t.TempDir()
	blobs := sourceblob.New(filepath.Join(storage, "source-content"))
	store := workspacebaseline.New(nil, blobs, filepath.Join(storage, "manifests"))
	roots := []projectroot.RootRef{{ID: "root", Path: branch, IsPrimary: true}}

	testutil.FailErr(t, "mkdir item", os.MkdirAll(filepath.Join(branch, "item"), 0o755))
	testutil.FailErr(t, "write child", os.WriteFile(filepath.Join(branch, "item", "child.txt"), []byte("baseline"), 0o644))
	testutil.FailErr(t, "write changed", os.WriteFile(filepath.Join(branch, "changed.txt"), []byte("before"), 0o644))

	baselinePath, err := store.Capture(ctx, "worker", workspacebaseline.Branch(roots, branch))
	testutil.FailErr(t, "capture baseline", err)

	testutil.FailErr(t, "remove item", os.RemoveAll(filepath.Join(branch, "item")))
	testutil.FailErr(t, "symlink item", os.Symlink("elsewhere", filepath.Join(branch, "item")))
	testutil.FailErr(t, "modify changed", os.WriteFile(filepath.Join(branch, "changed.txt"), []byte("after"), 0o644))

	capture, err := store.CaptureOverlay(ctx, "worker", baselinePath, roots, branch)
	testutil.FailErr(t, "capture overlay", err)

	// Inject raw rows below the replaced parent (as legacy captures could write):
	// one shadowing a baseline child with content, and one extra non-baseline child.
	hiddenBody := []byte("leaked-through-link")
	sum := sha256.Sum256(hiddenBody)
	hiddenSHA := hex.EncodeToString(sum[:])
	_, _, _, err = blobs.Put(ctx, hiddenSHA, hiddenBody)
	testutil.FailErr(t, "store hidden blob", err)
	testutil.FailErr(t, "make overlay writable", os.Chmod(capture.Path, 0o600))
	dbConn, err := sql.Open("sqlite", capture.Path)
	testutil.FailErr(t, "open overlay db", err)
	defer func() { _ = dbConn.Close() }()
	_, err = dbConn.ExecContext(ctx, `
		INSERT OR REPLACE INTO files (root_id, scope_rel, path, size, mtime_ns, mode, sha256, opaque, deleted, link_target)
		VALUES
			('root', 'item/child.txt', 'item/child.txt', 19, 0, ?, ?, 0, 0, ''),
			('root', 'item/extra.txt', 'item/extra.txt', 19, 0, ?, ?, 0, 0, '')
	`, uint32(0o644), hiddenSHA, uint32(0o644), hiddenSHA)
	testutil.FailErr(t, "inject hidden overlay rows", err)
	testutil.FailErr(t, "close overlay db", dbConn.Close())
	testutil.FailErr(t, "restore overlay permissions", os.Chmod(capture.Path, 0o400))

	result := &WorkerResult{
		task: &api.WorkerTask{
			WorkerFolders: api.WorkerFolders{WorkspaceOverlayPath: capture.Path, WorkspaceBaselinePath: baselinePath},
		},
		evidence: workspace.BranchEvidence{Roots: roots},
		capture:  true,
	}

	// Baseline child below replaced parent must be reported as deleted, never returning raw row bytes.
	body, present, err := result.PublishedContent(ctx, "root", "item/child.txt")
	testutil.FailErr(t, "published bytes for shadowed baseline child", err)
	if present || body.SHA256 != "" {
		t.Fatalf("shadowed baseline child: got (%q, %v), want (nil, false)", body.Body, present)
	}

	// Non-baseline child below replaced parent is not part of the result and must return an error.
	if _, _, err := result.PublishedContent(ctx, "root", "item/extra.txt"); err == nil {
		t.Fatalf("extra child below replaced parent: expected error, got nil")
	}

	// Unrelated changed file still returns its published bytes.
	content, present, err := result.PublishedContent(ctx, "root", "changed.txt")
	testutil.FailErr(t, "published bytes for changed.txt", err)
	if !present || string(content.Body) != "after" {
		t.Fatalf("changed.txt: got (%q, %v), want (%q, true)", content.Body, present, "after")
	}
}

func TestWorkerResultCapturedComputesEndStateOnce(t *testing.T) {
	ctx := t.Context()
	branch := t.TempDir()
	storage := t.TempDir()
	blobs := sourceblob.New(filepath.Join(storage, "source-content"))
	store := workspacebaseline.New(nil, blobs, filepath.Join(storage, "manifests"))
	roots := []projectroot.RootRef{{ID: "root", Path: branch, IsPrimary: true}}

	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		testutil.FailErr(t, "seed "+name, os.WriteFile(filepath.Join(branch, name), []byte("before-"+name), 0o644))
	}
	baselinePath, err := store.Capture(ctx, "worker", workspacebaseline.Branch(roots, branch))
	testutil.FailErr(t, "capture baseline", err)
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		testutil.FailErr(t, "edit "+name, os.WriteFile(filepath.Join(branch, name), []byte("after-"+name), 0o644))
	}
	capture, err := store.CaptureOverlay(ctx, "worker", baselinePath, roots, branch)
	testutil.FailErr(t, "capture overlay", err)
	testbaseline.RecordBranch(t, "root", branch, branch)

	result := &WorkerResult{
		task: &api.WorkerTask{
			WorkerFolders: api.WorkerFolders{
				WorkspaceRoot: branch, WorkspaceOverlayPath: capture.Path, WorkspaceBaselinePath: baselinePath,
			},
		},
		evidence: workspace.BranchEvidence{Roots: roots},
		capture:  true,
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := result.Changes(canceled); err == nil {
		t.Fatal("expected canceled Changes to fail")
	}
	if _, _, err := result.PublishedContent(canceled, "root", "a.txt"); err == nil {
		t.Fatal("expected canceled PublishedContent to fail")
	}

	changes, err := result.Changes(ctx)
	testutil.FailErr(t, "changes after canceled attempt", err)
	if len(changes.Entries) != 3 {
		t.Fatalf("changes count = %d, want 3", len(changes.Entries))
	}

	// Remove both manifest databases after the first pass so any second pass fails immediately.
	testutil.FailErr(t, "chmod baseline", os.Chmod(baselinePath, 0o600))
	testutil.FailErr(t, "remove baseline", os.Remove(baselinePath))
	testutil.FailErr(t, "chmod overlay", os.Chmod(capture.Path, 0o600))
	testutil.FailErr(t, "remove overlay", os.Remove(capture.Path))

	changesAgain, err := result.Changes(ctx)
	testutil.FailErr(t, "second changes call from cached end state", err)
	if len(changesAgain.Entries) != 3 {
		t.Fatalf("second changes count = %d, want 3", len(changesAgain.Entries))
	}
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		content, present, err := result.PublishedContent(ctx, "root", name)
		testutil.FailErr(t, "published bytes "+name, err)
		want := "after-" + name
		if !present || string(content.Body) != want {
			t.Fatalf("PublishedContent(%q) = (%q, %v), want (%q, true)", name, content.Body, present, want)
		}
	}
}

func TestOverlayPlanSeparatesSameRelPathAcrossAttachedFolders(t *testing.T) {
	roots := []projectroot.RootRef{
		{ID: "primary", Label: "main", Path: t.TempDir(), IsPrimary: true},
		{ID: "docs", Label: "docs", Path: t.TempDir()},
	}
	manifestA := checkpoint.Manifest{
		CheckpointID: "cp-a",
		Entries: []checkpoint.ManifestEntry{
			{Path: layeredfs.QualifiedPath{RootID: "primary", Rel: "README.md"}, Kind: layeredfs.EntryRegular},
		},
	}
	manifestB := checkpoint.Manifest{
		CheckpointID: "cp-b",
		Entries: []checkpoint.ManifestEntry{
			{Path: layeredfs.QualifiedPath{RootID: "docs", Rel: "README.md"}, Kind: layeredfs.EntryRegular},
		},
	}

	changesA, err := CheckpointResult(&api.WorkerTask{}, roots, nil, manifestA).Changes(t.Context())
	testutil.FailErr(t, "inspect primary root change", err)
	entriesA, err := WorkerChangedEntries(changesA.Entries)
	testutil.FailErr(t, "entries A", err)

	changesB, err := CheckpointResult(&api.WorkerTask{}, roots, nil, manifestB).Changes(t.Context())
	testutil.FailErr(t, "inspect attached root change", err)
	entriesB, err := WorkerChangedEntries(changesB.Entries)
	testutil.FailErr(t, "entries B", err)

	pathsA := workercompletion.EntryPaths(entriesA)
	pathsB := workercompletion.EntryPaths(entriesB)
	if !slices.Equal(pathsA, []string{"README.md"}) || !slices.Equal(pathsB, []string{"@docs/README.md"}) {
		t.Fatalf("EntryPaths = (%v, %v), want ([README.md], [@docs/README.md])", pathsA, pathsB)
	}

	plan := overlayplan.Build([]overlayplan.LatestResult{
		{
			Worker: "a",
			Handle: "r-a",
			Jobs: []api.WorkerTask{{
				ID:     "job-a",
				Result: &api.WorkerResult{ChangeReport: &api.WorkerChangeReport{ChangedPaths: pathsA}},
			}},
		},
		{
			Worker: "b",
			Handle: "r-b",
			Jobs: []api.WorkerTask{{
				ID:     "job-b",
				Result: &api.WorkerResult{ChangeReport: &api.WorkerChangeReport{ChangedPaths: pathsB}},
			}},
		},
	})
	if len(plan.SharedPaths) != 0 {
		t.Fatalf("SharedPaths = %+v, want none for README.md in separate attached folders", plan.SharedPaths)
	}
}
