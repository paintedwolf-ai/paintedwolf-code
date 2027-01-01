package git

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func stageFixture(t *testing.T) string {
	t.Helper()
	return CloneFixtureRepo(t, "stage-fixture", func(dir string) {
		gittest.Init(t, dir)
		gittest.Run(t, dir, "config", "user.name", "Test")
		gittest.Run(t, dir, "config", "user.email", "test@example.com")
		for name, body := range map[string]string{"a.txt": "base\n", "gone.txt": "bye\n", "other.txt": "other\n"} {
			testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644))
		}
		gittest.Run(t, dir, "add", "--", "a.txt", "gone.txt", "other.txt")
		gittest.Run(t, dir, "commit", "-m", "Initial")
		testutil.FailErr(t, "unrelated staged edit", os.WriteFile(filepath.Join(dir, "other.txt"), []byte("staged elsewhere\n"), 0o644))
		gittest.Run(t, dir, "add", "--", "other.txt")
	})
}

func handExpectedStage0(t *testing.T, dir, path, mode string) ExpectedIndexEntry {
	t.Helper()
	return ExpectedIndexEntry{
		Path:     path,
		Stage:    0,
		Mode:     mode,
		ObjectID: strings.TrimSpace(gittest.Run(t, dir, "rev-parse", ":"+path)),
	}
}

func TestStageWritesExactIndexEntriesAndLeavesTheWorkTree(t *testing.T) {
	t.Parallel()
	dir := stageFixture(t)
	var reviewed []RestoreFile
	result, err := NewManager().Operate(t.Context(), dir, OperationRequest{
		Kind: "stage",
		Entries: []IndexEntry{
			{Path: "a.txt", Mode: "100755", Content: []byte("index only\n")},
			{Path: "new/b.txt", Mode: "100644", Content: []byte("created\n")},
			{Path: "gone.txt", Remove: true},
		},
		ExpectedEntries: []ExpectedIndexEntry{
			handExpectedStage0(t, dir, "a.txt", "100644"),
			handExpectedStage0(t, dir, "gone.txt", "100644"),
		},
		Review: func(_ context.Context, files []RestoreFile) error {
			reviewed = files
			return nil
		},
	})
	testutil.FailErr(t, "stage", err)
	if result.Status != "completed" {
		t.Fatalf("stage = %+v", result)
	}
	if len(reviewed) != 3 || !reviewed[0].IndexOnly {
		t.Fatalf("review = %+v", reviewed)
	}
	if got := gittest.Run(t, dir, "show", ":a.txt"); got != "index only\n" {
		t.Fatalf("index a.txt = %q", got)
	}
	if got := gittest.Run(t, dir, "ls-files", "-s", "a.txt"); !strings.HasPrefix(got, "100755 ") {
		t.Fatalf("index mode = %q", got)
	}
	if got := gittest.Run(t, dir, "show", ":new/b.txt"); got != "created\n" {
		t.Fatalf("index new/b.txt = %q", got)
	}
	if got := gittest.Run(t, dir, "ls-files", "gone.txt"); got != "" {
		t.Fatalf("gone.txt still staged: %q", got)
	}
	if got := gittest.Run(t, dir, "show", ":other.txt"); got != "staged elsewhere\n" {
		t.Fatalf("unrelated staged work changed: %q", got)
	}
	data, err := os.ReadFile(filepath.Join(dir, "a.txt"))
	testutil.FailErr(t, "read work tree", err)
	if string(data) != "base\n" {
		t.Fatalf("work tree changed: %q", data)
	}
	if _, err := os.Stat(filepath.Join(dir, "new", "b.txt")); !os.IsNotExist(err) {
		t.Fatalf("stage created a work tree file: %v", err)
	}
}

func TestStageRecordsConflictStages(t *testing.T) {
	t.Parallel()
	dir := stageFixture(t)
	result, err := NewManager().Operate(t.Context(), dir, OperationRequest{
		Kind:            "stage",
		Entries:         []IndexEntry{{Path: "a.txt", Mode: "100644", Stages: &[3][]byte{[]byte("base\n"), []byte("ours\n"), []byte("theirs\n")}}},
		ExpectedEntries: []ExpectedIndexEntry{handExpectedStage0(t, dir, "a.txt", "100644")},
	})
	testutil.FailErr(t, "stage conflict", err)
	if result.Status != "conflicts" || len(result.After.Conflicts) != 1 || result.After.Conflicts[0] != "a.txt" {
		t.Fatalf("conflict = %+v", result)
	}
	for stage, want := range map[string]string{"1": "base\n", "2": "ours\n", "3": "theirs\n"} {
		if got := gittest.Run(t, dir, "show", ":"+stage+":a.txt"); got != want {
			t.Fatalf("stage %s = %q", stage, got)
		}
	}
	conflictExpected := []ExpectedIndexEntry{
		{Path: "a.txt", Stage: 1, Mode: "100644", ObjectID: strings.TrimSpace(gittest.Run(t, dir, "rev-parse", ":1:a.txt"))},
		{Path: "a.txt", Stage: 2, Mode: "100644", ObjectID: strings.TrimSpace(gittest.Run(t, dir, "rev-parse", ":2:a.txt"))},
		{Path: "a.txt", Stage: 3, Mode: "100644", ObjectID: strings.TrimSpace(gittest.Run(t, dir, "rev-parse", ":3:a.txt"))},
	}
	if _, err := NewManager().Operate(t.Context(), dir, OperationRequest{
		Kind:            "stage",
		Entries:         []IndexEntry{{Path: "a.txt", Mode: "100644", Content: []byte("resolved\n")}},
		ExpectedEntries: conflictExpected,
	}); err != nil {
		t.Fatalf("staging a resolution over a conflict: %v", err)
	}
	if got := gittest.Run(t, dir, "ls-files", "-u"); got != "" {
		t.Fatalf("conflict stages remain: %q", got)
	}
}

func TestStageRefusesInvalidRequests(t *testing.T) {
	t.Parallel()
	dir := stageFixture(t)
	for name, entries := range map[string][]IndexEntry{
		"empty":     nil,
		"mode":      {{Path: "a.txt", Mode: "160000", Content: []byte("x")}},
		"duplicate": {{Path: "a.txt", Mode: "100644"}, {Path: "a.txt", Remove: true}},
		"escape":    {{Path: "../out.txt", Mode: "100644"}},
		"absolute":  {{Path: filepath.Join(dir, "a.txt"), Mode: "100644"}},
	} {
		_, err := NewManager().Operate(t.Context(), dir, OperationRequest{Kind: "stage", Entries: entries, ExpectedEntries: []ExpectedIndexEntry{}})
		var refusal *OperationError
		if !errors.As(err, &refusal) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// A stage request without ExpectedEntries (nil) must be refused, not fall back to an unguarded write.
	_, err := NewManager().Operate(t.Context(), dir, OperationRequest{
		Kind:    "stage",
		Entries: []IndexEntry{{Path: "a.txt", Mode: "100644", Content: []byte("unguarded\n")}},
	})
	var refusal *OperationError
	if !errors.As(err, &refusal) || refusal.Reason != RefusedIndexEntryInvalid {
		t.Fatalf("missing ExpectedEntries: err = %v, want OperationError(expected_index_required)", err)
	}
	if got := gittest.Run(t, dir, "show", ":a.txt"); got != "base\n" {
		t.Fatalf("a.txt modified despite missing ExpectedEntries: %q", got)
	}
}

func TestMergeFileMarksConflictsWithLabels(t *testing.T) {
	t.Parallel()
	merged, conflicts, err := MergeFile(t.Context(), []byte("a\nours\nc\n"), []byte("a\nb\nc\n"), []byte("a\ntheirs\nc\n"))
	testutil.FailErr(t, "merge conflict", err)
	if conflicts != 1 || string(merged) != "a\n<<<<<<< ours\nours\n=======\ntheirs\n>>>>>>> theirs\nc\n" {
		t.Fatalf("merged %d: %q", conflicts, merged)
	}
	merged, conflicts, err = MergeFile(t.Context(), []byte("A\nb\nc\n"), []byte("a\nb\nc\n"), []byte("a\nb\nC\n"))
	testutil.FailErr(t, "clean merge", err)
	if conflicts != 0 || string(merged) != "A\nb\nC\n" {
		t.Fatalf("clean merge %d: %q", conflicts, merged)
	}
}

func TestStagePreservesSymbolicLinkIndexMode(t *testing.T) {
	t.Parallel()
	dir := stageFixture(t)
	result, err := NewManager().Operate(t.Context(), dir, OperationRequest{
		Kind:            "stage",
		Entries:         []IndexEntry{{Path: "link", Mode: "120000", Content: []byte("a.txt")}},
		ExpectedEntries: []ExpectedIndexEntry{},
	})
	testutil.FailErr(t, "stage symbolic link", err)
	if result.Status != "completed" || !strings.HasPrefix(gittest.Run(t, dir, "ls-files", "--stage", "--", "link"), "120000 ") || gittest.Run(t, dir, "show", ":link") != "a.txt" {
		t.Fatalf("stage symbolic link %+v", result)
	}
	if _, err := os.Lstat(filepath.Join(dir, "link")); !os.IsNotExist(err) {
		t.Fatal("index operation created a saved link")
	}
}

func TestStageReusesExistingObjectWithMetadataReview(t *testing.T) {
	t.Parallel()
	dir := stageFixture(t)
	oid := strings.TrimSpace(gittest.Run(t, dir, "rev-parse", ":a.txt"))
	var reviewed []RestoreFile
	result, err := NewManager().Operate(t.Context(), dir, OperationRequest{
		Kind:            "stage",
		Entries:         []IndexEntry{{Path: "a.txt", Remove: true}, {Path: "renamed", Mode: "100644", ObjectID: oid}},
		ExpectedEntries: []ExpectedIndexEntry{{Path: "a.txt", Stage: 0, Mode: "100644", ObjectID: oid}},
		Review:          func(_ context.Context, files []RestoreFile) error { reviewed = files; return nil },
	})
	testutil.FailErr(t, "reuse existing index object", err)
	if result.Status != "completed" || strings.TrimSpace(gittest.Run(t, dir, "rev-parse", ":renamed")) != oid {
		t.Fatalf("stage %+v", result)
	}
	if len(reviewed) != 2 {
		t.Fatalf("reviewed %d paths", len(reviewed))
	}
	for _, file := range reviewed {
		if len(file.Before.Bytes) != 0 || len(file.After.Bytes) != 0 || file.Before.ObjectID == "" && file.After.ObjectID == "" {
			t.Fatalf("review read blob bytes %+v", file)
		}
	}
}

func TestStageRefusesConcurrentIndexChangeUnderIndexLock(t *testing.T) {
	t.Parallel()
	dir := stageFixture(t)

	// 1. Change between computing ExpectedEntries and rehearsal is refused
	// through the real Operate flow before review even runs.
	expectedBefore := []ExpectedIndexEntry{handExpectedStage0(t, dir, "a.txt", "100644")}
	testutil.FailErr(t, "write newer a.txt", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("newer-before-rehearsal\n"), 0o644))
	gittest.Run(t, dir, "add", "--", "a.txt")

	reviewed := false
	_, err := NewManager().Operate(t.Context(), dir, OperationRequest{
		Kind:            "stage",
		Entries:         []IndexEntry{{Path: "a.txt", Mode: "100644", Content: []byte("stale-stage\n")}},
		ExpectedEntries: expectedBefore,
		Review: func(_ context.Context, _ []RestoreFile) error {
			reviewed = true
			return nil
		},
	})
	var refusal *OperationError
	if !errors.As(err, &refusal) || refusal.Reason != RefusedRepositoryChanged {
		t.Fatalf("Operate with stale ExpectedEntries err = %v, want OperationError(index_changed)", err)
	}
	if reviewed {
		t.Fatal("Review ran despite index changing between compute and rehearsal")
	}
	if got := gittest.Run(t, dir, "show", ":a.txt"); got != "newer-before-rehearsal\n" {
		t.Fatalf("index a.txt = %q, want newer-before-rehearsal\\n preserved", got)
	}

	// 2. Change occurring after validation and before runStage acquires
	// .git/index.lock is refused under the lock using the request's ExpectedEntries.
	plan, err := planOperation(t.Context(), dir, OperationRequest{
		Kind:            "stage",
		Entries:         []IndexEntry{{Path: "a.txt", Mode: "100644", Content: []byte("stale-stage\n")}},
		ExpectedEntries: []ExpectedIndexEntry{handExpectedStage0(t, dir, "a.txt", "100644")},
	})
	testutil.FailErr(t, "plan stage", err)
	testutil.FailErr(t, "write newer a.txt", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("newer-external\n"), 0o644))
	gittest.Run(t, dir, "add", "--", "a.txt")

	_, code, runErr := plan.runStage(gitstate.Rehearse(t.Context()), dir)
	if runErr == nil || code == 0 {
		t.Fatalf("runStage succeeded over concurrently staged a.txt: code=%d err=%v", code, runErr)
	}
	refusal = nil
	if !errors.As(runErr, &refusal) || refusal.Reason != RefusedRepositoryChanged {
		t.Fatalf("runStage err = %v, want OperationError(index_changed)", runErr)
	}
	if got := gittest.Run(t, dir, "show", ":a.txt"); got != "newer-external\n" {
		t.Fatalf("index a.txt = %q, want newer-external\\n preserved", got)
	}

	// 3. Control: a concurrent index change on an unrelated path does not block a.txt
	// and is preserved by the locked index publication.
	planFresh, err := planOperation(t.Context(), dir, OperationRequest{
		Kind:            "stage",
		Entries:         []IndexEntry{{Path: "a.txt", Mode: "100644", Content: []byte("stale-stage\n")}},
		ExpectedEntries: []ExpectedIndexEntry{handExpectedStage0(t, dir, "a.txt", "100644")},
	})
	testutil.FailErr(t, "plan fresh stage", err)
	testutil.FailErr(t, "write unrelated file", os.WriteFile(filepath.Join(dir, "other.txt"), []byte("unrelated-newer\n"), 0o644))
	gittest.Run(t, dir, "add", "--", "other.txt")

	_, code, runErr = planFresh.runStage(gitstate.Rehearse(t.Context()), dir)
	testutil.FailErr(t, "runStage with unrelated concurrent change", runErr)
	if code != 0 {
		t.Fatalf("runStage code = %d, want 0", code)
	}
	if got := gittest.Run(t, dir, "show", ":a.txt"); got != "stale-stage\n" {
		t.Fatalf("index a.txt = %q, want stale-stage\\n", got)
	}
	if got := gittest.Run(t, dir, "show", ":other.txt"); got != "unrelated-newer\n" {
		t.Fatalf("index other.txt = %q, want unrelated-newer\\n preserved", got)
	}
}

func TestStageReplacesTrackedFolderWithFile(t *testing.T) {
	t.Parallel()
	dir := stageFixture(t)
	testutil.FailErr(t, "mkdir dir", os.MkdirAll(filepath.Join(dir, "dir"), 0o755))
	testutil.FailErr(t, "write dir/a.txt", os.WriteFile(filepath.Join(dir, "dir", "a.txt"), []byte("nested\n"), 0o644))
	gittest.Run(t, dir, "add", "--", "dir/a.txt")

	result, err := NewManager().Operate(t.Context(), dir, OperationRequest{
		Kind:            "stage",
		Entries:         []IndexEntry{{Path: "dir", Mode: "100644", Content: []byte("file-at-dir\n")}},
		ExpectedEntries: []ExpectedIndexEntry{handExpectedStage0(t, dir, "dir/a.txt", "100644")},
	})
	testutil.FailErr(t, "stage file replacing folder", err)
	if result.Status != OperationCompleted {
		t.Fatalf("stage status = %q diagnostics = %q", result.Status, result.Diagnostics)
	}
	if got := gittest.Run(t, dir, "show", ":dir"); got != "file-at-dir\n" {
		t.Fatalf("index dir = %q, want file-at-dir\\n", got)
	}
	if got := gittest.Run(t, dir, "ls-files", "--", "dir/a.txt"); got != "" {
		t.Fatalf("old folder entry dir/a.txt still in index: %q", got)
	}
}

func TestStageRefusesConcurrentFileAtParentPath(t *testing.T) {
	t.Parallel()
	dir := stageFixture(t)
	expectedBefore := []ExpectedIndexEntry{}

	// Concurrently stage a file at parent path "dir" before Operate rehearses.
	testutil.FailErr(t, "write file dir", os.WriteFile(filepath.Join(dir, "dir"), []byte("parent-file\n"), 0o644))
	gittest.Run(t, dir, "add", "--", "dir")

	_, err := NewManager().Operate(t.Context(), dir, OperationRequest{
		Kind:            "stage",
		Entries:         []IndexEntry{{Path: "dir/a.txt", Mode: "100644", Content: []byte("child\n")}},
		ExpectedEntries: expectedBefore,
	})
	var refusal *OperationError
	if !errors.As(err, &refusal) || refusal.Reason != RefusedRepositoryChanged {
		t.Fatalf("Operate over concurrently staged parent file err = %v, want OperationError(index_changed)", err)
	}
	if got := gittest.Run(t, dir, "show", ":dir"); got != "parent-file\n" {
		t.Fatalf("index dir = %q, want parent-file\\n preserved", got)
	}

	// Control: when the caller observed the file at "dir" in ExpectedEntries,
	// staging "dir/a.txt" through the real flow succeeds and replaces "dir".
	result, err := NewManager().Operate(t.Context(), dir, OperationRequest{
		Kind:            "stage",
		Entries:         []IndexEntry{{Path: "dir/a.txt", Mode: "100644", Content: []byte("child\n")}},
		ExpectedEntries: []ExpectedIndexEntry{handExpectedStage0(t, dir, "dir", "100644")},
	})
	testutil.FailErr(t, "stage child replacing parent file", err)
	if result.Status != OperationCompleted {
		t.Fatalf("stage status = %q diagnostics = %q", result.Status, result.Diagnostics)
	}
	if got := gittest.Run(t, dir, "show", ":dir/a.txt"); got != "child\n" {
		t.Fatalf("index dir/a.txt = %q, want child\\n", got)
	}
	if got := gittest.Run(t, dir, "ls-files", "--", "dir"); strings.Contains(got, "\ndir\n") || got == "dir\n" {
		t.Fatalf("old parent file dir still in index: %q", got)
	}
}

func TestStageRefusesHeldIndexLockWithLockFileMessage(t *testing.T) {
	t.Parallel()
	dir := stageFixture(t)
	lockPath := filepath.Join(dir, ".git", "index.lock")

	result, err := NewManager().Operate(t.Context(), dir, OperationRequest{
		Kind:            "stage",
		Entries:         []IndexEntry{{Path: "a.txt", Mode: "100644", Content: []byte("blocked-by-lock\n")}},
		ExpectedEntries: []ExpectedIndexEntry{handExpectedStage0(t, dir, "a.txt", "100644")},
		Review: func(_ context.Context, _ []RestoreFile) error {
			return os.WriteFile(lockPath, []byte("held"), 0o600)
		},
	})
	testutil.FailErr(t, "operate under held lock", err)
	defer func() { _ = os.Remove(lockPath) }()
	if result.Status != OperationFailed {
		t.Fatalf("status = %q, want failed", result.Status)
	}
	if !strings.Contains(result.Diagnostics, "index.lock") || (!strings.Contains(result.Diagnostics, "another Git command") && !strings.Contains(result.Diagnostics, "interrupted")) {
		t.Fatalf("diagnostics = %q, want lock file path and another Git command / interrupted explanation", result.Diagnostics)
	}
	if !strings.Contains(result.Diagnostics, "wait") || !strings.Contains(result.Diagnostics, "remove") {
		t.Fatalf("diagnostics = %q, want next-step guidance to wait or remove the lock file", result.Diagnostics)
	}
	if _, statErr := os.Stat(lockPath); statErr != nil {
		t.Fatalf("held index.lock was removed or missing: %v", statErr)
	}
}
