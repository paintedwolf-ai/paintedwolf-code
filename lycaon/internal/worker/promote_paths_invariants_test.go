package worker

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testvolume"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

type dropTestHarness struct {
	source  string
	service *MergeService
	task    *api.WorkerTask
	jobID   string
	db      *db.Store
}

func newDropTestHarness(t *testing.T, seedSource func(source string), mutateWorker func(branch string)) dropTestHarness {
	t.Helper()
	return newDropTestHarnessIn(t, t.TempDir(), seedSource, mutateWorker)
}

func newDropTestHarnessIn(t *testing.T, source string, seedSource func(source string), mutateWorker func(branch string)) dropTestHarness {
	t.Helper()
	ctx := t.Context()
	if seedSource != nil {
		seedSource(source)
	}
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, "root-id", source)
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	dataDir := testbaseline.DataDir(t, database)

	selector := platform.NewSelector(platform.Config{})
	selector.BudgetFor = func(class adapter.BudgetClass) adapter.BudgetFact {
		return adapter.BudgetFact{Class: class, Limit: 1 << 20, EntryCost: 1}
	}
	selector.Confinement = nil
	manager := workspace.NewManager(filepath.Join(dataDir, "worker-branches"), selector, workspace.Filesystem{})

	queueServices := NewSQLServices(database, 4)
	queue := queueServices.Queue
	queue.Branches.SetBaselineStore(sourceledger.New(database, filepath.Join(dataDir, "source-content"), sourceledger.Timing{}).Baselines)
	queue.Branches.SetWorkerWorkspaceManager(manager)

	id, err := queue.Enqueue(ctx, api.WorkerTask{ParentSessionID: "parent",
		ProjectID:       testdbseed.DefaultProjectID,
		WorkspacePath:   source,
		WorkspaceRootID: "root-id",
		Scope:           &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}},
		AgentType:       "implementer",
		Prompt:          "work",
		Brief:           "work",
	})
	testutil.FailErr(t, "enqueue", err)

	next, err := queue.ClaimNext(ctx, ClaimRequest{
		ProjectID:       testdbseed.DefaultProjectID,
		ClaimedBy:       "test",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "claim next", err)
	task, err := queue.Branches.ClaimWorkerBranch(ctx, id)
	testutil.FailErr(t, "claim branch", err)
	task.ClaimToken = next.ClaimToken

	if mutateWorker != nil {
		mutateWorker(task.WorkspaceRoot)
	}
	if won, err := queue.Complete(ctx, task, api.WorkerResult{Status: "complete"}); err != nil || !won {
		t.Fatalf("Complete: won=%v err=%v", won, err)
	}

	svc := &MergeService{
		Queue:    queue.reads,
		Branches: queue.Branches,
		Store:    queueServices.Promotions,
		DataDir:  dataDir,
	}
	return dropTestHarness{source: source, service: svc, task: task, jobID: id, db: database}
}

func (h dropTestHarness) promoteWithDrops(t *testing.T, drops ...string) api.WorkerMergeResult {
	t.Helper()
	var resolutions []api.WorkerPromoteResolution
	for _, d := range drops {
		resolutions = append(resolutions, api.WorkerPromoteResolution{
			Path:   d,
			Action: api.WorkerPromoteResolutionActionDrop,
		})
	}
	out, err := h.service.PromoteOverlay(t.Context(), "parent", h.jobID, api.PromoteOverlayInput{
		Resolutions: resolutions,
	})
	testutil.FailErr(t, "PromoteOverlay", err)
	if out.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("status = %q, want merged (out=%+v)", out.Status, out)
	}
	return out
}

type pathSnapshot struct {
	Exists  bool
	Kind    string // "file", "dir", "link", "other"
	Bytes   []byte // a link's target
	Mode    fs.FileMode
	Entries []string // sorted child names for dirs
}

func snapshotTree(t *testing.T, root string) map[string]pathSnapshot {
	t.Helper()
	snap := map[string]pathSnapshot{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == "." {
			entries := readDirNames(t, path)
			info, err := os.Lstat(path)
			if err != nil {
				return err
			}
			snap["."] = pathSnapshot{Exists: true, Kind: "dir", Mode: info.Mode().Perm(), Entries: entries}
			return nil
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		ps := pathSnapshot{Exists: true, Mode: info.Mode().Perm()}
		switch {
		case info.IsDir():
			ps.Kind = "dir"
			ps.Entries = readDirNames(t, path)
		case info.Mode().IsRegular():
			ps.Kind = "file"
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			ps.Bytes = raw
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			ps.Kind, ps.Bytes = "link", []byte(target)
		default:
			ps.Kind = "other"
		}
		snap[rel] = ps
		return nil
	})
	testutil.FailErr(t, "snapshotTree", err)
	return snap
}

func readDirNames(t *testing.T, dir string) []string {
	t.Helper()
	des, err := os.ReadDir(dir)
	testutil.FailErr(t, "ReadDir", err)
	names := make([]string, 0, len(des))
	for _, de := range des {
		names = append(names, de.Name())
	}
	sort.Strings(names)
	return names
}

func assertPathSnapshotEqual(t *testing.T, path string, want, got pathSnapshot) {
	t.Helper()
	if want.Exists != got.Exists {
		t.Fatalf("path %q existence changed: before=%v after=%v", path, want.Exists, got.Exists)
	}
	if !want.Exists {
		return
	}
	if want.Kind != got.Kind {
		t.Fatalf("path %q kind changed: before=%q after=%q", path, want.Kind, got.Kind)
	}
	if want.Mode != got.Mode {
		t.Fatalf("path %q mode changed: before=%o after=%o", path, want.Mode, got.Mode)
	}
	if !bytes.Equal(want.Bytes, got.Bytes) {
		t.Fatalf("path %q bytes changed: before=%q after=%q", path, string(want.Bytes), string(got.Bytes))
	}
}

func assertReceiptInvariants(t *testing.T, out api.WorkerMergeResult) (appliedSet, droppedSet map[string]bool) {
	t.Helper()
	appliedSet = map[string]bool{}
	droppedSet = map[string]bool{}
	appliedFromStatus := 0
	for _, row := range out.PathStatus {
		switch row.Status {
		case api.WorkerPromotePathOutcomeApplied:
			appliedFromStatus++
			appliedSet[row.Path] = true
		case api.WorkerPromotePathOutcomeDropped:
			droppedSet[row.Path] = true
		default:
			t.Fatalf("unexpected path_status outcome %q for %q", row.Status, row.Path)
		}
	}
	if len(out.Applied) != appliedFromStatus {
		t.Fatalf("len(Applied)=%d != applied status count=%d (Applied=%v, PathStatus=%+v)", len(out.Applied), appliedFromStatus, out.Applied, out.PathStatus)
	}
	for _, p := range out.Applied {
		if droppedSet[p] {
			t.Fatalf("dropped path %q appeared in Applied", p)
		}
		if !appliedSet[p] {
			t.Fatalf("Applied path %q missing applied status", p)
		}
	}
	return appliedSet, droppedSet
}

func writeFile(t *testing.T, root, rel, content string, mode fs.FileMode) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	testutil.FailErr(t, "mkdir "+rel, os.MkdirAll(filepath.Dir(abs), 0o755))
	testutil.FailErr(t, "write "+rel, os.WriteFile(abs, []byte(content), mode))
	testutil.FailErr(t, "chmod "+rel, os.Chmod(abs, mode))
}

func TestExpandResolutionDropFoldersSegmentBoundaryAndDirInAllowed(t *testing.T) {
	allowed := map[string]struct{}{
		"out":          {},
		"out/a.o":      {},
		"out/sub/b.o":  {},
		"output/x":     {},
		"src/main.go":  {},
		"README.md":    {},
		"README.md.bk": {},
	}
	expanded := expandResolutionDropFolders([]api.WorkerPromoteResolution{
		{Path: "out", Action: api.WorkerPromoteResolutionActionDrop},
	}, allowed)
	var got []string
	for _, r := range expanded {
		got = append(got, r.Path)
	}
	sort.Strings(got)
	want := []string{"out", "out/a.o", "out/sub/b.o"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("expanded = %v, want %v", got, want)
	}

	// Folder NOT in allowed behaves identically for descendants and still respects segment boundaries.
	delete(allowed, "out")
	expanded2 := expandResolutionDropFolders([]api.WorkerPromoteResolution{
		{Path: "out", Action: api.WorkerPromoteResolutionActionDrop},
	}, allowed)
	var got2 []string
	for _, r := range expanded2 {
		got2 = append(got2, r.Path)
	}
	sort.Strings(got2)
	want2 := []string{"out/a.o", "out/sub/b.o"}
	if !reflect.DeepEqual(got2, want2) {
		t.Fatalf("expanded2 = %v, want %v", got2, want2)
	}
}

func TestDropIsHonestNamedExamples(t *testing.T) {
	t.Run("dropped edit keeps original bytes and mode", func(t *testing.T) {
		h := newDropTestHarness(t, func(src string) {
			writeFile(t, src, "README.md", "original readme\n", 0o644)
			writeFile(t, src, "keep.txt", "before\n", 0o644)
		}, func(branch string) {
			writeFile(t, branch, "README.md", "worker edited readme\n", 0o600)
			writeFile(t, branch, "keep.txt", "after\n", 0o644)
		})
		before := snapshotTree(t, h.source)
		out := h.promoteWithDrops(t, "README.md")
		after := snapshotTree(t, h.source)

		applied, dropped := assertReceiptInvariants(t, out)
		if !dropped["README.md"] || applied["README.md"] {
			t.Fatalf("README.md should be dropped: applied=%v dropped=%v", applied, dropped)
		}
		if !applied["keep.txt"] {
			t.Fatalf("keep.txt should be applied")
		}
		assertPathSnapshotEqual(t, "README.md", before["README.md"], after["README.md"])
		if string(after["keep.txt"].Bytes) != "after\n" {
			t.Fatalf("keep.txt = %q", after["keep.txt"].Bytes)
		}
	})

	t.Run("dropped deletion keeps file", func(t *testing.T) {
		h := newDropTestHarness(t, func(src string) {
			writeFile(t, src, "important.txt", "do not delete\n", 0o640)
			writeFile(t, src, "other.txt", "old\n", 0o644)
		}, func(branch string) {
			testutil.FailErr(t, "remove important", os.Remove(filepath.Join(branch, "important.txt")))
			writeFile(t, branch, "other.txt", "new\n", 0o644)
		})
		before := snapshotTree(t, h.source)
		out := h.promoteWithDrops(t, "important.txt")
		after := snapshotTree(t, h.source)

		_, dropped := assertReceiptInvariants(t, out)
		if !dropped["important.txt"] {
			t.Fatalf("important.txt should be dropped: %+v", out.PathStatus)
		}
		assertPathSnapshotEqual(t, "important.txt", before["important.txt"], after["important.txt"])
	})

	t.Run("dropped new file is absent and parent dir not created", func(t *testing.T) {
		h := newDropTestHarness(t, func(src string) {
			writeFile(t, src, "src/app.txt", "v1\n", 0o644)
		}, func(branch string) {
			writeFile(t, branch, "src/app.txt", "v2\n", 0o644)
			writeFile(t, branch, "scratch/temp/note.txt", "scratch\n", 0o644)
		})
		out := h.promoteWithDrops(t, "scratch/temp/note.txt")
		after := snapshotTree(t, h.source)

		applied, dropped := assertReceiptInvariants(t, out)
		if !dropped["scratch/temp/note.txt"] {
			t.Fatalf("note.txt should be dropped")
		}
		if !applied["src/app.txt"] {
			t.Fatalf("src/app.txt should be applied")
		}
		if after["scratch"].Exists || after["scratch/temp"].Exists || after["scratch/temp/note.txt"].Exists {
			t.Fatalf("dropped new file or its empty parent dirs were created: %+v", after)
		}
	})

	t.Run("dropped pre-existing folder keeps pre-existing files", func(t *testing.T) {
		h := newDropTestHarness(t, func(src string) {
			writeFile(t, src, "assets/logo.txt", "original-logo\n", 0o644)
			writeFile(t, src, "assets/untouched.txt", "stay\n", 0o644)
			writeFile(t, src, "main.txt", "v1\n", 0o644)
		}, func(branch string) {
			writeFile(t, branch, "assets/logo.txt", "changed-logo\n", 0o644)
			writeFile(t, branch, "assets/extra.txt", "new-asset\n", 0o644)
			writeFile(t, branch, "main.txt", "v2\n", 0o644)
		})
		before := snapshotTree(t, h.source)
		out := h.promoteWithDrops(t, "assets")
		after := snapshotTree(t, h.source)

		applied, dropped := assertReceiptInvariants(t, out)
		if !dropped["assets/logo.txt"] || !dropped["assets/extra.txt"] {
			t.Fatalf("assets changes should be dropped: %+v", out.PathStatus)
		}
		if dropped["assets/untouched.txt"] || applied["assets/untouched.txt"] {
			t.Fatalf("untouched file must not appear in path_status: %+v", out.PathStatus)
		}
		assertPathSnapshotEqual(t, "assets/logo.txt", before["assets/logo.txt"], after["assets/logo.txt"])
		assertPathSnapshotEqual(t, "assets/untouched.txt", before["assets/untouched.txt"], after["assets/untouched.txt"])
		if after["assets/extra.txt"].Exists {
			t.Fatalf("assets/extra.txt should remain absent")
		}
		if !reflect.DeepEqual(before["assets"].Entries, after["assets"].Entries) {
			t.Fatalf("assets entries changed: before=%v after=%v", before["assets"].Entries, after["assets"].Entries)
		}
	})

	t.Run("out does not select output/x and changed dir vs non-changed dir behave identically", func(t *testing.T) {
		h := newDropTestHarness(t, func(src string) {
			writeFile(t, src, "output/x", "old-x\n", 0o644)
		}, func(branch string) {
			// "out" is itself a new directory entry in the manifest.
			writeFile(t, branch, "out/a/b.o", "obj\n", 0o644)
			writeFile(t, branch, "output/x", "new-x\n", 0o644)
		})
		out := h.promoteWithDrops(t, "out")
		after := snapshotTree(t, h.source)

		applied, dropped := assertReceiptInvariants(t, out)
		if !applied["output/x"] || dropped["output/x"] {
			t.Fatalf("output/x must be applied, not dropped by 'out': applied=%v dropped=%v", applied, dropped)
		}
		if !dropped["out/a/b.o"] {
			t.Fatalf("out/a/b.o must be dropped")
		}
		if after["out"].Exists {
			t.Fatalf("dropped folder 'out' must not be created")
		}
		if string(after["output/x"].Bytes) != "new-x\n" {
			t.Fatalf("output/x = %q, want new-x", after["output/x"].Bytes)
		}
	})
}

func TestDropIsHonestDirectoryAndAncestorExamples(t *testing.T) {
	t.Run("empty directory created by worker and not dropped is created", func(t *testing.T) {
		h := newDropTestHarness(t, func(src string) {
			writeFile(t, src, "base.txt", "ok\n", 0o644)
		}, func(branch string) {
			testutil.FailErr(t, "mkdir empty", os.MkdirAll(filepath.Join(branch, "empty_dir"), 0o755))
		})
		out := h.promoteWithDrops(t)
		after := snapshotTree(t, h.source)

		applied, _ := assertReceiptInvariants(t, out)
		if !applied["empty_dir"] {
			t.Fatalf("empty_dir should be applied: %+v", out.PathStatus)
		}
		if !after["empty_dir"].Exists || after["empty_dir"].Kind != "dir" {
			t.Fatalf("empty_dir was not created: %+v", after["empty_dir"])
		}
	})

	t.Run("file dropped from folder whose other files are applied", func(t *testing.T) {
		h := newDropTestHarness(t, func(src string) {
			writeFile(t, src, "pkg/keep.txt", "before\n", 0o644)
		}, func(branch string) {
			writeFile(t, branch, "pkg/keep.txt", "after\n", 0o644)
			writeFile(t, branch, "pkg/drop_me.txt", "nope\n", 0o644)
		})
		out := h.promoteWithDrops(t, "pkg/drop_me.txt")
		after := snapshotTree(t, h.source)

		applied, dropped := assertReceiptInvariants(t, out)
		if !applied["pkg/keep.txt"] || !dropped["pkg/drop_me.txt"] {
			t.Fatalf("unexpected outcomes: applied=%v dropped=%v", applied, dropped)
		}
		if !after["pkg"].Exists || after["pkg"].Kind != "dir" {
			t.Fatalf("pkg dir must exist")
		}
		if after["pkg/drop_me.txt"].Exists {
			t.Fatalf("pkg/drop_me.txt must remain absent")
		}
		if string(after["pkg/keep.txt"].Bytes) != "after\n" {
			t.Fatalf("pkg/keep.txt = %q", after["pkg/keep.txt"].Bytes)
		}
	})

	t.Run("dropping entire changeset succeeds with zero applied and zero dirs created", func(t *testing.T) {
		h := newDropTestHarness(t, func(src string) {
			writeFile(t, src, "README.md", "stay\n", 0o644)
		}, func(branch string) {
			for i := 0; i < 5; i++ {
				writeFile(t, branch, fmt.Sprintf(".build/dir%d/sub/obj%d.o", i, i), "bytes", 0o644)
			}
		})
		before := snapshotTree(t, h.source)
		out := h.promoteWithDrops(t, ".build")
		after := snapshotTree(t, h.source)

		applied, dropped := assertReceiptInvariants(t, out)
		if len(applied) != 0 || len(out.Applied) != 0 {
			t.Fatalf("expected 0 applied, got Applied=%v", out.Applied)
		}
		if len(dropped) == 0 {
			t.Fatalf("expected dropped entries, got none")
		}
		if after[".build"].Exists {
			t.Fatalf(".build directory must not be created")
		}
		if !reflect.DeepEqual(before["."].Entries, after["."].Entries) {
			t.Fatalf("root entries changed: before=%v after=%v", before["."].Entries, after["."].Entries)
		}
	})

	t.Run("ancestor kind replacement preserves dropped descendant", func(t *testing.T) {
		h := newDropTestHarness(t, func(src string) {
			writeFile(t, src, "d/keep", "original keep\n", 0o640)
			writeFile(t, src, "other.txt", "v1\n", 0o644)
		}, func(branch string) {
			testutil.FailErr(t, "rm dir d", os.RemoveAll(filepath.Join(branch, "d")))
			writeFile(t, branch, "d", "regular file replacing dir\n", 0o644)
			writeFile(t, branch, "other.txt", "v2\n", 0o644)
		})
		before := snapshotTree(t, h.source)
		out := h.promoteWithDrops(t, "d/keep")
		after := snapshotTree(t, h.source)

		applied, dropped := assertReceiptInvariants(t, out)
		if !dropped["d"] || applied["d"] {
			t.Fatalf("replaced ancestor dir d must be dropped to preserve d/keep: applied=%v dropped=%v", applied, dropped)
		}
		if !applied["other.txt"] {
			t.Fatalf("other.txt should be applied: %+v", out.PathStatus)
		}
		assertPathSnapshotEqual(t, "d", before["d"], after["d"])
		assertPathSnapshotEqual(t, "d/keep", before["d/keep"], after["d/keep"])
		if string(after["other.txt"].Bytes) != "v2\n" {
			t.Fatalf("other.txt = %q, want v2", after["other.txt"].Bytes)
		}
	})

	t.Run("overlapping folder and child drops deduplicate deterministically", func(t *testing.T) {
		runOrder := func(drops ...string) api.WorkerMergeResult {
			h := newDropTestHarness(t, func(src string) {
				writeFile(t, src, "a/b.txt", "orig-b\n", 0o644)
				writeFile(t, src, "keep.txt", "v1\n", 0o644)
			}, func(branch string) {
				writeFile(t, branch, "a/b.txt", "new-b\n", 0o644)
				writeFile(t, branch, "a/c.txt", "new-c\n", 0o644)
				writeFile(t, branch, "keep.txt", "v2\n", 0o644)
			})
			before := snapshotTree(t, h.source)
			out := h.promoteWithDrops(t, drops...)
			after := snapshotTree(t, h.source)
			assertReceiptInvariants(t, out)
			assertPathSnapshotEqual(t, "a/b.txt", before["a/b.txt"], after["a/b.txt"])
			if after["a/c.txt"].Exists {
				t.Fatalf("a/c.txt should remain absent")
			}
			return out
		}
		out1 := runOrder("a", "a/b.txt")
		out2 := runOrder("a/b.txt", "a")
		out3 := runOrder("a/", "a", "a/b.txt")
		if !reflect.DeepEqual(out1.PathStatus, out2.PathStatus) || !reflect.DeepEqual(out1.PathStatus, out3.PathStatus) {
			t.Fatalf("overlapping drops produced non-deterministic path_status:\n1=%+v\n2=%+v\n3=%+v", out1.PathStatus, out2.PathStatus, out3.PathStatus)
		}
		if !reflect.DeepEqual(out1.Applied, out2.Applied) || !reflect.DeepEqual(out1.Applied, out3.Applied) {
			t.Fatalf("overlapping drops produced non-deterministic applied:\n1=%v\n2=%v\n3=%v", out1.Applied, out2.Applied, out3.Applied)
		}
	})
}

func TestDropScalingWideTreeSingleLeafDrop(t *testing.T) {
	// 1,000 directories and 3,500 files: single leaf drop must stay linear/near-linear (non-quadratic).
	allowed := make(map[string]struct{}, 4501)
	dirKinds := make(map[string]promoteDirEntryKind, 1001)
	allowed[".build"] = struct{}{}
	dirKinds[".build"] = promoteDirPresent
	for d := 0; d < 1000; d++ {
		dir := fmt.Sprintf(".build/d%04d", d)
		allowed[dir] = struct{}{}
		dirKinds[dir] = promoteDirPresent
		for f := 0; f < 3; f++ {
			allowed[fmt.Sprintf("%s/f%d.o", dir, f)] = struct{}{}
		}
	}
	for f := 0; f < 500; f++ {
		allowed[fmt.Sprintf("src/file%04d.go", f)] = struct{}{}
	}
	raw := []api.WorkerPromoteResolution{
		{Path: ".build/d0000/f0.o", Action: api.WorkerPromoteResolutionActionDrop},
		{Path: ".build/d0000/f1.o", Action: api.WorkerPromoteResolutionActionDrop},
		{Path: ".build/d0000/f2.o", Action: api.WorkerPromoteResolutionActionDrop},
		{Path: ".build/d0000/f0.o", Action: api.WorkerPromoteResolutionActionDrop}, // duplicate
	}
	start := time.Now()
	expanded := expandResolutionDropFolders(raw, allowed)
	if len(expanded) != 3 {
		t.Fatalf("expected 3 deduplicated expanded drops, got %d", len(expanded))
	}
	closed := closeDroppedDirectoriesWithKinds(dirKinds, raw, expanded, allowed)
	// .build/d0000 had all 3 children dropped so it must be implicitly dropped; .build still has 999 live subdirs.
	foundDir := false
	for _, r := range closed {
		if r.Path == ".build/d0000" && r.Action == api.WorkerPromoteResolutionActionDrop {
			foundDir = true
		}
		if r.Path == ".build" {
			t.Fatalf(".build must NOT be dropped when 999 sibling subdirs remain")
		}
	}
	if !foundDir {
		t.Fatalf("expected .build/d0000 to be implicitly dropped")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("wide tree drop took %v, expected < 500ms", elapsed)
	}
}

func TestDropIsHonestI4Property(t *testing.T) {
	// Deterministic randomized property test over generated source trees,
	// worker changes (creations, edits, deletions, mode changes, new & removed dirs),
	// and drop sets (individual files, folders, nested folders).
	for seed := int64(1); seed <= 25; seed++ {
		t.Run(fmt.Sprintf("seed_%02d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed * 7919))
			var initialFiles []string
			var initialDirs []string

			h := newDropTestHarness(t, func(src string) {
				// Seed source with a mix of top-level and nested files & directories.
				baseDirs := []string{"src", "src/sub", "docs", "old_dir", "old_dir/nested", "out", "output"}
				for _, d := range baseDirs {
					if rng.Intn(10) < 8 {
						testutil.FailErr(t, "mkdir "+d, os.MkdirAll(filepath.Join(src, filepath.FromSlash(d)), 0o755))
						initialDirs = append(initialDirs, d)
					}
				}
				candidates := []string{
					"README.md", "src/a.txt", "src/b.txt", "src/sub/c.txt",
					"docs/guide.md", "old_dir/x.txt", "old_dir/nested/y.txt",
					"out/keep.txt", "output/x.txt",
				}
				for _, f := range candidates {
					if rng.Intn(10) < 7 {
						mode := fs.FileMode(0o644)
						if rng.Intn(3) == 0 {
							mode = 0o600
						}
						writeFile(t, src, f, fmt.Sprintf("init-%s-%d\n", f, seed), mode)
						initialFiles = append(initialFiles, f)
					}
				}
			}, func(branch string) {
				// Apply a variety of worker mutations:
				// 1. Edit / mode-change / delete existing files.
				for _, f := range initialFiles {
					switch rng.Intn(4) {
					case 0: // edit
						writeFile(t, branch, f, fmt.Sprintf("edited-%s-%d\n", f, seed), 0o644)
					case 1: // mode change only
						abs := filepath.Join(branch, filepath.FromSlash(f))
						testutil.FailErr(t, "chmod", os.Chmod(abs, 0o755))
					case 2: // delete
						_ = os.Remove(filepath.Join(branch, filepath.FromSlash(f)))
					case 3: // leave untouched
					}
				}
				// 2. Create new files in existing and new directories.
				newFiles := []string{
					".build/a/f1.o", ".build/b/c/f2.o", "src/new.txt",
					"newdir/sub/file.txt", "out/gen.o", "output/gen.txt",
				}
				for _, f := range newFiles {
					if rng.Intn(10) < 7 {
						writeFile(t, branch, f, fmt.Sprintf("new-%s-%d\n", f, seed), 0o644)
					}
				}
				// 3. Create an empty directory.
				if rng.Intn(2) == 0 {
					testutil.FailErr(t, "mkdir empty", os.MkdirAll(filepath.Join(branch, "empty_new"), 0o755))
				}
				// 4. Remove an existing directory (if present).
				if rng.Intn(2) == 0 {
					_ = os.RemoveAll(filepath.Join(branch, "old_dir"))
				}
			})

			before := snapshotTree(t, h.source)

			// Pick a drop set from folders and individual paths.
			dropPool := []string{
				".build", "README.md", "src/a.txt", "old_dir", "old_dir/x.txt",
				"newdir", "newdir/sub/file.txt", "out", "empty_new", "docs",
			}
			var drops []string
			for _, cand := range dropPool {
				if rng.Intn(10) < 4 {
					drops = append(drops, cand)
				}
			}

			out := h.promoteWithDrops(t, drops...)
			after := snapshotTree(t, h.source)

			appliedSet, droppedSet := assertReceiptInvariants(t, out)

			// 1. Every explicitly dropped changed path (and every path covered by a folder drop)
			// must have outcome dropped and equal its pre-promotion snapshot.
			for p := range droppedSet {
				assertPathSnapshotEqual(t, p, before[p], after[p])
			}
			for _, d := range drops {
				clean := strings.TrimSuffix(filepath.ToSlash(filepath.Clean(d)), "/")
				for _, row := range out.PathStatus {
					if row.Path == clean || strings.HasPrefix(row.Path, clean+"/") {
						if row.Status != api.WorkerPromotePathOutcomeDropped {
							t.Fatalf("path %q covered by drop %q has status %q, want dropped", row.Path, d, row.Status)
						}
					}
				}
				// Even if clean wasn't in PathStatus (e.g. pre-existing dir whose files were all untouched),
				// any existing path covered by drop must remain unchanged.
				for p, snap := range before {
					if p == clean || strings.HasPrefix(p, clean+"/") {
						assertPathSnapshotEqual(t, p, snap, after[p])
					}
				}
				for p, snap := range after {
					if p == clean || strings.HasPrefix(p, clean+"/") {
						assertPathSnapshotEqual(t, p, before[p], snap)
					}
				}
			}

			// 2. For every directory that has no applied entry at or below it:
			// existence and entry list must equal the pre-promotion snapshot.
			allDirs := map[string]struct{}{}
			for p, s := range before {
				if p != "." && s.Kind == "dir" {
					allDirs[p] = struct{}{}
				}
			}
			for p, s := range after {
				if p != "." && s.Kind == "dir" {
					allDirs[p] = struct{}{}
				}
			}
			for _, row := range out.PathStatus {
				for dir := filepath.ToSlash(filepath.Dir(row.Path)); dir != "." && dir != ""; dir = filepath.ToSlash(filepath.Dir(dir)) {
					allDirs[dir] = struct{}{}
				}
			}
			for dir := range allDirs {
				hasApplied := appliedSet[dir]
				if !hasApplied {
					prefix := dir + "/"
					for ap := range appliedSet {
						if strings.HasPrefix(ap, prefix) {
							hasApplied = true
							break
						}
					}
				}
				if hasApplied {
					continue
				}
				bSnap := before[dir]
				aSnap := after[dir]
				if bSnap.Exists != aSnap.Exists {
					t.Fatalf("dir %q with no applied entry at/below changed existence: before=%v after=%v (drops=%v, applied=%v, dropped=%v)",
						dir, bSnap.Exists, aSnap.Exists, drops, out.Applied, droppedSet)
				}
				if bSnap.Exists && !reflect.DeepEqual(bSnap.Entries, aSnap.Entries) {
					t.Fatalf("dir %q with no applied entry at/below changed entries: before=%v after=%v",
						dir, bSnap.Entries, aSnap.Entries)
				}
			}
		})
	}
}

// landingCase is one place, cNNNN/out/p, that the worker and the project each left in some state,
// and the choices made for it and for a second path: a file in it, or its other spelling.
type landingCase struct {
	base, worker, project string
	choice, second        api.WorkerPromoteResolutionAction
}

const (
	landingUnchanged = "unchanged"
	landingAbsent    = "absent"
	landingFile      = "file"
	landingFolder    = "folder"
	landingLink      = "link"
	landingRespelled = "respelled"
	// landingOuterGone means that the folder around the place is gone.
	landingOuterGone = "outer folder gone"
	landingMerged    = "merged by the choice"
)

func (c landingCase) secondPath() string {
	if c.worker == landingRespelled {
		return "P"
	}
	return "p/a"
}

func landingCases(choice api.WorkerPromoteResolutionAction) []landingCase {
	choices := []api.WorkerPromoteResolutionAction{"", api.WorkerPromoteResolutionActionKeepOurs, api.WorkerPromoteResolutionActionKeepTheirs, api.WorkerPromoteResolutionActionDrop, api.WorkerPromoteResolutionActionKeepBoth}
	var cases []landingCase
	for _, base := range []string{landingAbsent, landingFile, landingFolder, landingLink} {
		for _, worker := range []string{landingAbsent, landingFile, landingFolder, landingLink, landingRespelled, landingOuterGone} {
			for _, project := range []string{landingUnchanged, landingAbsent, landingFile, landingFolder, landingLink} {
				if base == landingAbsent && (worker == landingAbsent || worker == landingRespelled) {
					continue
				}
				seconds := choices[:1]
				if base == landingFolder || worker == landingFolder || worker == landingRespelled {
					seconds = choices
				}
				for _, second := range seconds {
					cases = append(cases, landingCase{base: base, worker: worker, project: project, choice: choice, second: second})
				}
			}
		}
	}
	return cases
}

// makeLandingState leaves one side of a case at dir.
func makeLandingState(t *testing.T, dir, was, state, who string) {
	t.Helper()
	place := filepath.Join(dir, "out", "p")
	switch state {
	case landingUnchanged:
		return
	case landingOuterGone:
		testutil.FailErr(t, "remove outer folder", os.RemoveAll(filepath.Join(dir, "out")))
		return
	case landingRespelled:
		testutil.FailErr(t, "respell", os.Rename(place, filepath.Join(dir, "out", "P")))
		return
	}
	if state != was || state == landingLink {
		testutil.FailErr(t, "remove", os.RemoveAll(place))
	}
	switch state {
	case landingFile:
		writeFile(t, dir, "out/p", who+" p\n", 0o644)
	case landingFolder:
		writeFile(t, dir, "out/p/a", who+" a\n", 0o644)
		writeFile(t, dir, "out/p/"+who+"/c", who+" c\n", 0o600)
	case landingLink:
		testutil.FailErr(t, "link", os.Symlink("to-"+who, place))
	}
}

// Whatever a worker and the project did to a place, and whatever is chosen for it: a landing keeps
// what was kept as it was, takes away and changes only what the worker's result names, and lands
// nothing where it is refused. Undone, it leaves the project as it was.
func TestLandingChangesOnlyWhatItNames(t *testing.T) {
	name := func(s string) string { return s }
	if layeredfs.ProbeNameFolding(t.TempDir()).Case {
		name = strings.ToLower
	}
	landingChangesOnlyWhatItNames(t, func(t *testing.T) string { return t.TempDir() }, name)
}

// The same on a volume that takes two spellings for one name.
func TestLandingChangesOnlyWhatItNamesWhereCaseIsIgnored(t *testing.T) {
	if layeredfs.ProbeNameFolding(t.TempDir()).Case {
		t.Skip("the volume ignores case by itself")
	}
	volume, ran := testvolume.New(t, testvolume.Folding)
	if ran {
		return
	}
	if !layeredfs.ProbeNameFolding(volume.Dir(t, "probe")).Case {
		t.Skip("this volume does not ignore case")
	}
	landingChangesOnlyWhatItNames(t, func(t *testing.T) string {
		dir := volume.Dir(t, filepath.Base(t.Name()))
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		return dir
	}, strings.ToLower)
}

func landingChangesOnlyWhatItNames(t *testing.T, project func(*testing.T) string, name func(string) string) {
	for _, choice := range []api.WorkerPromoteResolutionAction{"", api.WorkerPromoteResolutionActionKeepOurs, api.WorkerPromoteResolutionActionKeepTheirs, api.WorkerPromoteResolutionActionDrop, api.WorkerPromoteResolutionActionKeepBoth} {
		t.Run("choice_"+string(choice), func(t *testing.T) { landCases(t, project(t), landingCases(choice), name) })
	}
}

func landCases(t *testing.T, source string, cases []landingCase, name func(string) string) {
	folder := func(i int) string { return fmt.Sprintf("c%04d", i) }
	var worker map[string]pathSnapshot
	h := newDropTestHarnessIn(t, source, func(src string) {
		for i, c := range cases {
			writeFile(t, src, folder(i)+"/out/k", "k\n", 0o644)
			makeLandingState(t, filepath.Join(src, folder(i)), landingAbsent, c.base, "base")
		}
	}, func(branch string) {
		for i, c := range cases {
			makeLandingState(t, filepath.Join(branch, folder(i)), c.base, c.worker, "worker")
		}
		worker = snapshotTree(t, branch)
	})
	for i, c := range cases {
		makeLandingState(t, filepath.Join(source, folder(i)), c.base, c.project, "project")
	}
	before := snapshotTree(t, source)
	named := map[string]bool{}
	changedPaths, inspectErr := session.InspectOverlayChanges(t.Context(), h.task, nil, "")
	testutil.FailErr(t, "inspect changes", inspectErr)
	for _, path := range changedPaths {
		named[path] = true
	}

	// at finds a path of the project by any spelling that is one name with it.
	at := func(snapshot map[string]pathSnapshot, path string) pathSnapshot {
		for _, spelling := range []string{path, strings.Replace(path, "/out/P", "/out/p", 1), strings.Replace(path, "/out/p", "/out/P", 1)} {
			if found := snapshot[spelling]; found.Exists && name(spelling) == name(path) {
				return found
			}
		}
		return pathSnapshot{}
	}
	refused := map[int]bool{}
	sent := map[string]api.WorkerPromoteResolutionAction{}
	attempt := func() (api.WorkerMergeResult, error) {
		var resolutions []api.WorkerPromoteResolution
		for i, c := range cases {
			if refused[i] {
				resolutions = append(resolutions, api.WorkerPromoteResolution{Path: folder(i), Action: api.WorkerPromoteResolutionActionDrop})
				continue
			}
			for path, choice := range c.choices(folder(i)) {
				if choice != api.WorkerPromoteResolutionActionDrop && !named[path] {
					continue
				}
				resolution := api.WorkerPromoteResolution{Path: path, Action: choice}
				if choice == api.WorkerPromoteResolutionActionKeepBoth {
					// Merged content has no place in a folder.
					if at(before, path).Kind == "dir" {
						continue
					}
					resolution.Content = landingMerged
				}
				sent[path] = choice
				resolutions = append(resolutions, resolution)
			}
		}
		return h.service.PromoteOverlay(t.Context(), "parent", h.jobID, api.PromoteOverlayInput{Resolutions: resolutions})
	}
	// A landing whose commit is refused is undone. It shows each refused case before the one landing
	// that a result has.
	_, err := h.db.ExecContext(t.Context(), `CREATE TRIGGER refuse_landing BEFORE UPDATE OF merge_status ON worker_jobs WHEN NEW.merge_status = 'merged' BEGIN SELECT RAISE(ABORT, 'refused by the test'); END`)
	testutil.FailErr(t, "refuse commits", err)
	for {
		out, err := attempt()
		if err == nil {
			t.Fatal("the landing was committed although its commit is refused")
		}
		after := snapshotTree(t, source)
		if !reflect.DeepEqual(before, after) {
			dir := promoteTransactionDir(h.service.hostDataDirFor(h.task), h.jobID)
			evidence, mkErr := os.MkdirTemp("/tmp", "refused-landing-")
			testutil.FailErr(t, "save evidence", mkErr)
			t.Logf("failure evidence %s: %v", evidence, err)
			testutil.FailErr(t, "record failure", os.WriteFile(filepath.Join(evidence, "failure.txt"), []byte(err.Error()), 0600))
			for name, snap := range map[string]map[string]pathSnapshot{"before": before, "after": after, "worker": worker} {
				raw, marshalErr := json.Marshal(snap)
				testutil.FailErr(t, "encode "+name, marshalErr)
				testutil.FailErr(t, "record "+name, os.WriteFile(filepath.Join(evidence, name+".json"), raw, 0600))
			}
			if copyErr := os.CopyFS(filepath.Join(evidence, "transaction"), os.DirFS(dir)); copyErr != nil {
				t.Logf("copy journal %s: %v", dir, copyErr)
			}
			for path := range before {
				assertPathSnapshotEqual(t, path, before[path], after[path])
			}
			t.Fatalf("an undone landing left more than there was: %v", err)
		}
		if len(out.Conflicts) == 0 {
			if !strings.Contains(err.Error(), "refused by the test") {
				t.Fatalf("a landing was refused without naming a path: %v", err)
			}
			break
		}
		known := len(refused)
		for _, conflict := range out.Conflicts {
			i, err := strconv.Atoi(conflict.Path[1:5])
			testutil.FailErr(t, "case of "+conflict.Path, err)
			if c := cases[i]; c.choice != "" && c.secondPath() == "p/a" && !named[folder(i)+"/out/p/a"] && named[folder(i)+"/out/p"] && len(c.choices(folder(i))) == 1 && before[folder(i)+"/out/p"].Kind != "dir" {
				t.Errorf("%+v: the choice made for its one changed path is refused: %v", c, conflict.Summary)
			}
			refused[i] = true
		}
		if len(refused) == known {
			t.Fatalf("a dropped case still stops the landing: %+v", out.Conflicts)
		}
	}
	_, err = h.db.ExecContext(t.Context(), `DROP TRIGGER refuse_landing`)
	testutil.FailErr(t, "allow commits", err)
	out, err := attempt()
	testutil.FailErr(t, "land", err)
	after := snapshotTree(t, source)
	_, dropped := assertReceiptInvariants(t, out)

	same := func(path string) bool {
		return reflect.DeepEqual(withoutEntries(before[path]), withoutEntries(after[path]))
	}
	// What is named may lie in a folder that is a link, and brings the folders around it.
	names, around := map[string]bool{}, map[string]bool{}
	for path := range named {
		lies := []string{path}
		for link := filepath.Dir(path); link != "."; link = filepath.Dir(link) {
			for _, side := range []map[string]pathSnapshot{before, after} {
				if place := at(side, link); place.Kind == "link" {
					lies = append(lies, filepath.Join(filepath.Dir(link), string(place.Bytes), strings.TrimPrefix(path, link)))
				}
			}
		}
		for _, place := range lies {
			names[name(place)] = true
			if !at(after, place).Exists && !after[place].Exists {
				continue
			}
			for folder := filepath.Dir(place); folder != "."; folder = filepath.Dir(folder) {
				around[name(folder)] = true
			}
		}
	}
	paths := slices.Collect(maps.Keys(before))
	for path := range after {
		if !before[path].Exists {
			paths = append(paths, path)
		}
	}
	for _, path := range paths {
		if path == "." || same(path) {
			continue
		}
		i, err := strconv.Atoi(path[1:5])
		testutil.FailErr(t, "case of "+path, err)
		state := fmt.Sprintf("%+v: %s was %s %q and is %s %q", cases[i], path, before[path].Kind, before[path].Bytes, after[path].Kind, after[path].Bytes)
		if refused[i] {
			t.Errorf("a refused case landed: %s", state)
			continue
		}
		madeAround := !before[path].Exists && after[path].Kind == "dir" && around[name(path)]
		if !names[name(path)] && !madeAround {
			t.Errorf("a landing changed what the result does not name: %s", state)
		}
		if dropped[path] && !madeAround {
			t.Errorf("a path reported as dropped changed: %s", state)
		}
		for above := path; above != "."; above = filepath.Dir(above) {
			choice, made := sent[above]
			// Keeping a folder that the project has says nothing of the paths in it. Dropping one does.
			if !made || (above != path && choice == api.WorkerPromoteResolutionActionKeepOurs && at(before, above).Kind == "dir") {
				continue
			}
			if choice == api.WorkerPromoteResolutionActionKeepOurs || choice == api.WorkerPromoteResolutionActionDrop {
				t.Errorf("a kept path changed: %s", state)
			}
			break
		}
	}
	assertLandingCaseChoices(t, cases, name, named, sent, refused, before, worker, after, at)
	t.Logf("%d cases, %d refused", len(cases), len(refused))
}

func assertLandingCaseChoices(
	t *testing.T,
	cases []landingCase,
	name func(string) string,
	named map[string]bool,
	sent map[string]api.WorkerPromoteResolutionAction,
	refused map[int]bool,
	before, worker, after map[string]pathSnapshot,
	at func(map[string]pathSnapshot, string) pathSnapshot,
) {
	t.Helper()
	keeps := func(choice api.WorkerPromoteResolutionAction) bool {
		return choice == api.WorkerPromoteResolutionActionKeepOurs || choice == api.WorkerPromoteResolutionActionDrop
	}
	for i, c := range cases {
		folder := fmt.Sprintf("c%04d", i)
		path := folder + "/out/p"
		other := folder + "/out/P"
		first, choseFirst := sent[path]
		second, choseSecond := sent[other]
		if name(path) == name(other) && choseFirst && choseSecond && first != second && !(keeps(first) && keeps(second)) && !refused[i] {
			t.Errorf("%+v: two different choices for one file were taken for one", c)
		}
		if refused[i] || !named[path] || c.second != "" {
			continue
		}
		switch c.choice {
		case api.WorkerPromoteResolutionActionKeepTheirs:
			if want, got := at(worker, path), at(after, path); want.Kind != got.Kind || !bytes.Equal(want.Bytes, got.Bytes) {
				t.Errorf("%+v: the worker's %s %q was chosen and %s %q landed", c, want.Kind, want.Bytes, got.Kind, got.Bytes)
			}
		case api.WorkerPromoteResolutionActionKeepBoth:
			if got := at(after, path); at(before, path).Kind != "dir" && string(got.Bytes) != landingMerged {
				t.Errorf("%+v: merged content was chosen and %s %q landed", c, got.Kind, got.Bytes)
			}
		case api.WorkerPromoteResolutionActionDrop, api.WorkerPromoteResolutionActionKeepOurs:
			if want, got := withoutEntries(at(before, path)), withoutEntries(at(after, path)); want.Kind != got.Kind || !bytes.Equal(want.Bytes, got.Bytes) {
				t.Errorf("%+v: the project's %s %q was kept and %s %q landed", c, want.Kind, want.Bytes, got.Kind, got.Bytes)
			}
		}
	}
}

func (c landingCase) choices(folder string) map[string]api.WorkerPromoteResolutionAction {
	out := map[string]api.WorkerPromoteResolutionAction{}
	if c.choice != "" {
		out[folder+"/out/p"] = c.choice
	}
	if c.second != "" {
		out[folder+"/out/"+c.secondPath()] = c.second
	}
	return out
}

// withoutEntries is a folder's own state; what is in it is compared by its own path.
func withoutEntries(path pathSnapshot) pathSnapshot {
	path.Entries = nil
	return path
}

// TestDropReceiptEvidenceSample emits a human-readable receipt and before/after tree
// when PW_BR03_RECEIPT_DIR is set (and always asserts the session-shaped drop invariants).
func TestDropReceiptEvidenceSample(t *testing.T) {
	h := newDropTestHarness(t, func(src string) {
		writeFile(t, src, "README.md", "# Project\nOriginal content.\n", 0o644)
		for i := 1; i <= 8; i++ {
			writeFile(t, src, fmt.Sprintf("src/file%d.go", i), fmt.Sprintf("package src\n// v1 %d\n", i), 0o644)
		}
	}, func(branch string) {
		// Worker edits 8 source files, edits README.md (which we'll also drop), and creates .build artifacts.
		writeFile(t, branch, "README.md", "# Project\nUnwanted edit.\n", 0o644)
		for i := 1; i <= 8; i++ {
			writeFile(t, branch, fmt.Sprintf("src/file%d.go", i), fmt.Sprintf("package src\n// v2 %d\n", i), 0o644)
		}
		for i := 0; i < 4; i++ {
			writeFile(t, branch, fmt.Sprintf(".build/target%d/obj/unit%d.o", i, i), "compiled-bytes", 0o644)
		}
	})
	before := snapshotTree(t, h.source)
	out := h.promoteWithDrops(t, ".build", "README.md")
	after := snapshotTree(t, h.source)

	applied, dropped := assertReceiptInvariants(t, out)
	if len(applied) != 8 {
		t.Fatalf("applied count = %d, want 8", len(applied))
	}
	if !dropped["README.md"] || after[".build"].Exists {
		t.Fatalf("expected README.md dropped and .build absent")
	}
	assertPathSnapshotEqual(t, "README.md", before["README.md"], after["README.md"])

	if receiptDir := strings.TrimSpace(os.Getenv("PW_BR03_RECEIPT_DIR")); receiptDir != "" {
		testutil.FailErr(t, "mkdir receiptDir", os.MkdirAll(receiptDir, 0o755))
		raw, err := json.MarshalIndent(out, "", "  ")
		testutil.FailErr(t, "marshal receipt", err)
		testutil.FailErr(t, "write receipt", os.WriteFile(filepath.Join(receiptDir, "folder-drop-receipt.json"), append(raw, '\n'), 0o644))
		var treeBuf strings.Builder
		treeBuf.WriteString("=== BEFORE PROMOTION ===\n")
		writeSnapshotListing(&treeBuf, before)
		treeBuf.WriteString("\n=== AFTER PROMOTION (drop=[\".build\", \"README.md\"]) ===\n")
		writeSnapshotListing(&treeBuf, after)
		testutil.FailErr(t, "write tree", os.WriteFile(filepath.Join(receiptDir, "source-tree-before-after.txt"), []byte(treeBuf.String()), 0o644))
	}
}

func writeSnapshotListing(b *strings.Builder, snap map[string]pathSnapshot) {
	keys := make([]string, 0, len(snap))
	for k := range snap {
		if k != "." {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		s := snap[k]
		if s.Kind == "dir" {
			fmt.Fprintf(b, "dir  %04o %s\n", s.Mode, k)
		} else {
			fmt.Fprintf(b, "file %04o %s (%d bytes) %q\n", s.Mode, k, len(s.Bytes), string(s.Bytes))
		}
	}
}

func TestRemainingPromoteWorkInvariants_appliedPathsDropOut(t *testing.T) {
	t.Parallel()

	assessment := PromoteAssessment{
		CleanPaths: []string{"safe.go", "also.go"},
		MergeResults: []PromoteMergeResult{
			{Path: "safe.go", Content: "safe\n"},
			{Path: "also.go", Content: "also\n"},
		},
		Conflicts: []PromoteConflict{
			{Path: "conflict.go", Reason: api.WorkerPromoteReasonThreeWayUnresolved},
		},
	}

	remaining := remainingPromoteWork(assessment, []string{"conflict.go", "safe.go"})
	if len(remaining.Conflicts) != 0 {
		t.Fatalf("conflicts = %v want none", remaining.Conflicts)
	}
	if len(remaining.CleanPaths) != 1 || remaining.CleanPaths[0] != "also.go" {
		t.Fatalf("clean paths = %v want [also.go]", remaining.CleanPaths)
	}
	if len(remaining.MergeResults) != 1 || remaining.MergeResults[0].Path != "also.go" {
		t.Fatalf("merge results = %v want also.go only", remaining.MergeResults)
	}
}

func TestRemainingPromoteWorkInvariants_emptyWhenAllApplied(t *testing.T) {
	t.Parallel()

	assessment := PromoteAssessment{
		CleanPaths: []string{"safe.go"},
		Conflicts: []PromoteConflict{
			{Path: "conflict.go", Reason: api.WorkerPromoteReasonThreeWayUnresolved},
		},
	}
	remaining := remainingPromoteWork(assessment, []string{"safe.go", "conflict.go"})
	if !mergeComplete(remaining) {
		t.Fatalf("remaining = %+v want complete", remaining)
	}
}

func TestRemainingPromoteWorkInvariants_preservesUnappliedConflicts(t *testing.T) {
	t.Parallel()

	assessment := PromoteAssessment{
		Conflicts: []PromoteConflict{
			{Path: "a.go", Reason: api.WorkerPromoteReasonThreeWayUnresolved},
			{Path: "b.go", Reason: api.WorkerPromoteReasonThreeWayUnresolved},
		},
	}
	remaining := remainingPromoteWork(assessment, []string{"a.go"})
	if len(remaining.Conflicts) != 1 || remaining.Conflicts[0].Path != "b.go" {
		t.Fatalf("remaining conflicts = %v want [b.go]", remaining.Conflicts)
	}
}
