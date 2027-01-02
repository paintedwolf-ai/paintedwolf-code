package native

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/tools/readcaps"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// workerFolderFixture is a folder with one file that a worker writes on its own
// branch, over a real ledger.
type workerFolderFixture struct{ nativeWalkFixture }

func newWorkerFolderFixture(t *testing.T) *workerFolderFixture {
	t.Helper()
	f := &workerFolderFixture{newNativeWalkFixture(t)}
	testutil.FailErr(t, "write fixture", os.WriteFile(filepath.Join(f.dir, "main.go"), []byte("package main\n"), 0o644))
	return f
}

func (f *workerFolderFixture) workerContext() tools.ToolContext {
	tc := f.tc
	tc.Identity.WorkerJobID = "job-1"
	tc.Source.WorkerBranchRoot = f.dir
	tc.Source.BranchWorkspace = testutil.CompleteBranchWorkspace{}
	tc.Source.SourceWorkspaceKind = wire.SourceWorkspaceKindWorker
	return tc
}

var errSourceLedgerFixture = errors.New("ledger unavailable")

type failingSourceRecorder struct{}

func (failingSourceRecorder) Record(context.Context, sourceledger.RecordInput) error {
	return errSourceLedgerFixture
}

func (failingSourceRecorder) Prepare(context.Context, []sourceledger.RecordInput) (sourceledger.PreparedRecording, error) {
	return nativefixture.PreparedCapture(func(context.Context, *sql.Tx) (sourceledger.TrackedFile, error) {
		return sourceledger.TrackedFile{}, errSourceLedgerFixture
	}), nil
}

func TestStreamOverwriteRecordsAddressableEvidence(t *testing.T) {
	dir := t.TempDir()
	st := bindLedgerForWrites(t, dir)
	tctx := nativefixture.Context(dir)
	tctx.Identity.ProjectID, tctx.Identity.SessionID, tctx.Identity.UserTurn = "p1", "s1", 1
	tctx.Source.SourceLedger = st
	tctx.Source.History = tools.SourceHistory{Files: st.History, Comparison: st.Comparisons, Git: st.Git, Authorship: st.Walk}
	tctx.Source.Commands = st.Commands
	tctx.Source.Observations = st.Inventory
	tctx.Source.GitMutations = st.Git
	tctx.Source.SourceMutations = projectsource.NewSourceMutationService(st.LedgerDB(), st)

	path := filepath.Join(dir, "copy.txt")
	testutil.FailErr(t, "seed destination", os.WriteFile(path, []byte("before\n"), 0o644))

	_, err := applyAgentStream(t.Context(), tctx, nothingUnread(path), agentStreamRequest{
		Target: testMutationTarget(path), Source: bytes.NewReader([]byte("after\n")),
		BeforeCommit: func(fseffect.Target, fseffect.Result) error { return nil },
	})
	testutil.FailErr(t, "stream overwrite", err)

	res, err := st.Walk.QueryWalk(t.Context(), "p1",
		sourceledger.Baseline{Kind: sourceledger.BaselineSession, SessionID: "s1"},
		10, 0, sourceledger.CommitLens{})
	testutil.FailErr(t, "query stream change", err)
	if len(res.Files) != 1 || res.Files[0].Tip.SHA256 != textfile.SHA256([]byte("after\n")) ||
		len(res.Files[0].Effects) != 1 || res.Files[0].Effects[0].Op != wire.SourceChangeOpWrite {
		t.Fatalf("stream evidence = %+v", res.Files)
	}
	diff, err := st.Comparisons.CompareEffect(t.Context(), "p1", res.Files[0].Effects[0].ID)
	testutil.FailErr(t, "diff stream change", err)
	if diff.Before.Content != "before\n" || diff.After.Content != "after\n" {
		t.Fatalf("stream diff = %+v", diff)
	}
}

func TestLargeStreamRecordsDigestAndSizeWithoutRetainingBody(t *testing.T) {
	dir := t.TempDir()
	ledger := bindLedgerForWrites(t, dir)
	tctx := nativefixture.Context(dir)
	tctx.Identity.ProjectID, tctx.Identity.SessionID = "p1", "s1"
	tctx.Source.SourceLedger = ledger
	tctx.Source.History = tools.SourceHistory{Files: ledger.History, Comparison: ledger.Comparisons, Git: ledger.Git, Authorship: ledger.Walk}
	tctx.Source.Commands = ledger.Commands
	tctx.Source.Observations = ledger.Inventory
	tctx.Source.GitMutations = ledger.Git
	tctx.Source.SourceMutations = projectsource.NewSourceMutationService(ledger.LedgerDB(), ledger)

	body := bytes.Repeat([]byte("x"), sourceblob.MaxRevisionContentBytes+1)
	path := filepath.Join(dir, "large.txt")
	_, err := applyAgentStream(t.Context(), tctx, nothingUnread(path), agentStreamRequest{
		Target: testMutationTarget(path), Source: bytes.NewReader(body),
	})
	testutil.FailErr(t, "stream large source", err)
	var hash, capture string
	var size int64
	testutil.FailErr(t, "read large revision", ledger.LedgerDB().QueryRowContext(t.Context(),
		`SELECT content_sha256, byte_size, capture_state FROM source_versions WHERE path='large.txt' AND state='content' ORDER BY seq DESC LIMIT 1`).Scan(&hash, &size, &capture))
	if hash != textfile.SHA256(body) || size != int64(len(body)) || capture != "metadata_only" {
		t.Fatalf("large revision = hash %s, size %d, capture %s", hash, size, capture)
	}
	evidence, err := captureAgentFileAt(testMutationTarget(path).Location, t.Context(), nil, true)
	testutil.FailErr(t, "capture large source", err)
	if evidence.content != nil || evidence.size != size || evidence.sha256 != hash {
		t.Fatalf("large source capture = %d retained bytes, size %d, hash %s", len(evidence.content), evidence.size, evidence.sha256)
	}
}

func TestExclusiveMoveRefusesAnOccupantAtRecapture(t *testing.T) {
	dir := t.TempDir()
	from := testMutationTarget(filepath.Join(dir, "source"))
	to := testMutationTarget(filepath.Join(dir, "destination"))
	to.noReplace = true
	testutil.FailErr(t, "seed source", os.WriteFile(from.Abs, []byte("source"), 0o600))
	testutil.FailErr(t, "create competing file", os.WriteFile(to.Abs, []byte("keep"), 0o600))
	_, err := renameAgentEntry(t.Context(), nativefixture.Context(dir), from, to, deleteTreeSummary{}, programDoorMemory(t))
	if !errors.Is(err, fseffect.ErrDestinationExists) {
		t.Fatalf("move error = %v", err)
	}
	for path, want := range map[string]string{from.Abs: "source", to.Abs: "keep"} {
		content, err := os.ReadFile(path)
		if err != nil || string(content) != want {
			t.Fatalf("after move %s = %q, %v", path, content, err)
		}
	}
}

func TestDirectoryRemovalRefusesAFileAtRecapture(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "selected")
	testutil.FailErr(t, "seed directory", os.Mkdir(path, 0o700))
	target := testMutationTarget(path)
	testutil.FailErr(t, "move directory", os.Rename(path, filepath.Join(dir, "moved")))
	testutil.FailErr(t, "write replacement", os.WriteFile(path, []byte("keep"), 0o600))
	err := removeAgentPath(t.Context(), nativefixture.Context(dir), nothingUnread(target.Abs), target, fseffect.RemoveFolder, "", programDoorMemory(t), nil)
	if !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("removal error = %v", err)
	}
	content, err := os.ReadFile(path)
	testutil.FailErr(t, "read replacement", err)
	if string(content) != "keep" {
		t.Fatalf("replacement changed to %q", content)
	}
}

func TestDeleteRecordsPreImageAndRenameRecordsTip(t *testing.T) {
	dir := t.TempDir()
	st := bindLedgerForWrites(t, dir)
	tctx := nativefixture.Context(dir)
	tctx.Identity.ProjectID, tctx.Identity.SessionID, tctx.Identity.UserTurn = "p1", "s1", 2
	tctx.Source.SourceLedger = st
	tctx.Source.History = tools.SourceHistory{Files: st.History, Comparison: st.Comparisons, Git: st.Git, Authorship: st.Walk}
	tctx.Source.Commands = st.Commands
	tctx.Source.Observations = st.Inventory
	tctx.Source.GitMutations = st.Git
	tctx.Source.SourceMutations = projectsource.NewSourceMutationService(st.LedgerDB(), st)

	deleted := filepath.Join(dir, "deleted.txt")
	testutil.FailErr(t, "seed deletion", os.WriteFile(deleted, []byte("gone\n"), 0o644))
	testutil.FailErr(t, "delete", removeAgentPath(t.Context(), tctx, nothingUnread(deleted), testMutationTarget(deleted), fseffect.RemoveFile, "", programDoorMemory(t), nil))
	deletedChanges, err := st.Walk.QueryWalk(t.Context(), "p1",
		sourceledger.Baseline{Kind: sourceledger.BaselineSession, SessionID: "s1"},
		10, 0, sourceledger.CommitLens{})
	testutil.FailErr(t, "query deletion", err)
	diff, err := st.Comparisons.CompareEffect(t.Context(), "p1", deletedChanges.Files[0].Effects[0].ID)
	testutil.FailErr(t, "diff deletion", err)
	if diff.Before.Content != "gone\n" || diff.After.Availability != wire.SourceContentAvailabilityAbsent {
		t.Fatalf("delete diff = %+v", diff)
	}

	from := filepath.Join(dir, "from.txt")
	to := filepath.Join(dir, "to.txt")
	testutil.FailErr(t, "seed rename", os.WriteFile(from, []byte("moved\n"), 0o644))
	_, err = renameAgentEntry(t.Context(), tctx, testMutationTarget(from), testMutationTarget(to), deleteTreeSummary{}, programDoorMemory(t))
	testutil.FailErr(t, "rename", err)
	res, err := st.Walk.QueryWalk(t.Context(), "p1",
		sourceledger.Baseline{Kind: sourceledger.BaselineSession, SessionID: "s1"},
		10, 0, sourceledger.CommitLens{})
	testutil.FailErr(t, "query rename", err)
	var rename *sourceledger.WalkFile
	for i := range res.Files {
		if res.Files[i].Path == "to.txt" {
			rename = &res.Files[i]
			break
		}
	}
	if rename == nil || rename.Tip.SHA256 != textfile.SHA256([]byte("moved\n")) ||
		len(rename.Effects) != 1 || rename.Effects[0].Op != wire.SourceChangeOpRename || rename.Effects[0].FromPath != "from.txt" {
		t.Fatalf("rename evidence = %+v", res.Files)
	}
}

func TestExternalMutationDoorDoesNotCreateProjectSource(t *testing.T) {
	projectDir := t.TempDir()
	st := bindLedgerForWrites(t, projectDir)
	tctx := nativefixture.Context(projectDir)
	tctx.Identity.ProjectID, tctx.Identity.SessionID, tctx.Identity.UserTurn = "p1", "s1", 3
	tctx.Source.SourceLedger = st
	tctx.Source.History = tools.SourceHistory{Files: st.History, Comparison: st.Comparisons, Git: st.Git, Authorship: st.Walk}
	tctx.Source.Commands = st.Commands
	tctx.Source.Observations = st.Inventory
	tctx.Source.GitMutations = st.Git
	tctx.Source.SourceMutations = projectsource.NewSourceMutationService(st.LedgerDB(), st)

	external := filepath.Join(t.TempDir(), "host-data.txt")

	testutil.FailErr(t, "external write", applyAgentFile(
		t.Context(), tctx, nothingUnread(external), testMutationTarget(external), []byte("host data\n"), nil, "",
	))
	gotExternal, err := os.ReadFile(external)
	testutil.FailErr(t, "read external write", err)
	if string(gotExternal) != "host data\n" {
		t.Fatalf("external bytes = %q, want %q", gotExternal, "host data\n")
	}
	res, err := st.Walk.QueryWalk(t.Context(), "p1",
		sourceledger.Baseline{Kind: sourceledger.BaselineSession, SessionID: "s1"},
		10, 0, sourceledger.CommitLens{})
	testutil.FailErr(t, "query project changes", err)
	if len(res.Files) != 0 {
		t.Fatalf("external write entered project source: %+v", res.Files)
	}
}

func TestAgentMutationReturnsLedgerFailureAfterLandedWrite(t *testing.T) {
	dir := t.TempDir()
	tctx := nativefixture.Context(dir)
	tctx.Identity.ProjectID = "p1"
	tctx.Source.SourceLedger = failingSourceRecorder{}
	path := filepath.Join(dir, "landed.txt")

	err := applyAgentFile(t.Context(), tctx, nothingUnread(path), testMutationTarget(path), []byte("landed\n"), nil, "")
	if !errors.Is(err, errSourceLedgerFixture) {
		t.Fatalf("error = %v, want ledger failure", err)
	}
	got, readErr := os.ReadFile(path)
	testutil.FailErr(t, "read landed write", readErr)
	if string(got) != "landed\n" {
		t.Fatalf("landed bytes = %q, want %q", got, "landed\n")
	}
}

func TestAgentFileFingerprintDoesNotRetainContent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "source")
	content := bytes.Repeat([]byte{0, 255, 1}, (4<<20)/3+1)
	testutil.FailErr(t, "seed binary source", os.WriteFile(path, content, 0o644))
	memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 36 << 10, State: 1})
	testutil.FailErr(t, "create metadata-only memory", err)
	evidence, err := captureAgentFileAt(testMutationTarget(path).Location, t.Context(), memory, false)
	testutil.FailErr(t, "fingerprint without body storage", err)
	if evidence.release != nil {
		defer evidence.release()
	}
	if !evidence.exists || evidence.content != nil || evidence.size != int64(len(content)) || evidence.sha256 != textfile.SHA256(content) {
		t.Fatalf("metadata-only evidence=%+v", evidence)
	}
	if peak := memory.Peak(); peak.State != 0 || peak.Working != 36<<10 {
		t.Fatalf("fingerprint admission=%+v", peak)
	}
	if used := memory.InUse(); used.State != 0 || used.Working != 0 {
		t.Fatalf("fingerprint leaked admission=%+v", used)
	}
}

func TestRemovalPreservesPostReviewReplacement(t *testing.T) {
	kinds := []string{"directory", "file", "link"}
	for _, branch := range []string{"project", "worker"} {
		for _, reviewed := range kinds {
			for _, arrived := range kinds {
				if reviewed != arrived || reviewed == "directory" {
					t.Run(branch+"/"+reviewed+"_to_"+arrived, func(t *testing.T) {
						checkRemovalReplacement(t, branch, reviewed, arrived, false)
					})
				}
			}
		}
	}
}

func TestEmptyFolderRemovalRemovesReviewedFolderAndRefusesLateChild(t *testing.T) {
	t.Run("removes_unreplaced_empty_folder", func(t *testing.T) {
		f := newWorkerFolderFixture(t)
		path := filepath.Join(f.dir, "empty")
		testutil.FailErr(t, "create empty folder", os.Mkdir(path, 0o700))
		testutil.FailErr(t, "remove reviewed empty folder", removeAgentPath(
			t.Context(), f.workerContext(), nothingUnread(path), testMutationTarget(path), fseffect.RemoveFolder, "", programDoorMemory(t), nil,
		))
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("removed folder stat = %v, want not exist", err)
		}
	})
	t.Run("refuses_late_child_after_review", func(t *testing.T) {
		f := newWorkerFolderFixture(t)
		tc := f.workerContext()
		ctx, memory := t.Context(), programDoorMemory(t)
		path := filepath.Join(f.dir, "empty")
		testutil.FailErr(t, "create empty folder", os.Mkdir(path, 0o700))
		target := testMutationTarget(path)
		before, err := captureRemovedEntry(ctx, target.Location, memory, true)
		testutil.FailErr(t, "capture folder", err)
		if before.release != nil {
			defer before.release()
		}
		mutation := agentMutation{Memory: memory, Op: wire.SourceChangeOpDelete, AbsPath: path, IsDir: before.isDir}
		testutil.FailErr(t, "measure removal", measureAgentRemoval(ctx, tc, target, &mutation, "empty"))
		testutil.FailErr(t, "review removal", reviewAgentMutation(ctx, tc, mutation, target.Location, fseffect.Location{}, false))
		child := filepath.Join(path, "keep.txt")
		testutil.FailErr(t, "add child after review", os.WriteFile(child, []byte("keep"), 0o600))
		if err := discardAgentEntry(ctx, tc, nothingUnread(target.Abs), target, mutation); err == nil {
			t.Fatal("removed non-empty folder")
		}
		got, err := os.ReadFile(child)
		testutil.FailErr(t, "read preserved child", err)
		if string(got) != "keep" {
			t.Fatalf("child content = %q, want keep", got)
		}
	})
}

func TestRecursiveRemovalKeepsAReplacementTreeOrLeaf(t *testing.T) {
	for _, branch := range []string{"project", "worker"} {
		for _, arrived := range []string{"directory", "file", "link"} {
			t.Run(branch+"/"+arrived, func(t *testing.T) { checkRemovalReplacement(t, branch, "directory", arrived, true) })
		}
	}
}

func checkRemovalReplacement(t *testing.T, branch, reviewed, arrived string, recursive bool) {
	f := newWorkerFolderFixture(t)
	tc := f.tc
	if branch == "worker" {
		tc = f.workerContext()
	}
	db := f.ledger.LedgerDB()
	tc.Source.SourceMutations = projectsource.NewSourceMutationService(db, f.ledger)
	ctx, memory := t.Context(), programDoorMemory(t)
	path := filepath.Join(f.dir, "selected")
	// A link and a regular file can have identical recorded bytes.
	create := func(kind string) {
		t.Helper()
		switch kind {
		case "directory":
			testutil.FailErr(t, "create directory", os.Mkdir(path, 0o700))
		case "file":
			testutil.FailErr(t, "create file", os.WriteFile(path, []byte("main.go"), 0o600))
		case "link":
			testutil.FailErr(t, "create link", os.Symlink("main.go", path))
		}
	}
	create(reviewed)
	target := testMutationTarget(path)

	before, err := captureRemovedEntry(ctx, target.Location, memory, true)
	testutil.FailErr(t, "capture selected entry", err)
	if before.release != nil {
		defer before.release()
	}
	mutation := agentMutation{Memory: memory, Op: wire.SourceChangeOpDelete, AbsPath: path,
		Before: before.content, BeforeSHA256: before.sha256, BeforeSize: before.size, IsDir: before.isDir, IsLink: before.isLink}
	mutation.Recursive = recursive
	testutil.FailErr(t, "measure removal", measureAgentRemoval(ctx, tc, target, &mutation, "selected"))
	if _, ok := recoverableRemoval(tc, mutation); ok != (branch == "project") || mutation.RemovalSnapshot != nil {
		t.Fatalf("unexpected removal path recoverable=%t snapshot=%v", ok, mutation.RemovalSnapshot)
	}
	testutil.FailErr(t, "review entry", reviewAgentMutation(ctx, tc, mutation, target.Location, fseffect.Location{}, false))
	testutil.FailErr(t, "move reviewed entry", os.Rename(path, filepath.Join(f.dir, "moved")))
	create(arrived)
	replacement, err := os.Lstat(path)
	testutil.FailErr(t, "capture replacement", err)
	err = discardAgentEntry(ctx, tc, nothingUnread(target.Abs), target, mutation)
	got, statErr := os.Lstat(path)
	var recorded int
	testutil.FailErr(t, "count operations", db.QueryRowContext(ctx, "SELECT count(*) FROM source_operations").Scan(&recorded))
	if err == nil || statErr != nil || !os.SameFile(replacement, got) || recorded != 0 {
		t.Fatalf("removal=%v replacement=%v recorded=%d", err, statErr, recorded)
	}
}

func TestRemovalKeepsTreeReplacedAfterInspection(t *testing.T) {
	for _, operation := range []string{"move", "delete"} {
		t.Run(operation, func(t *testing.T) {
			f := newWorkerFolderFixture(t)
			tc := f.workerContext()
			ctx, memory := t.Context(), programDoorMemory(t)
			dst := filepath.Join(f.dir, "selected")
			src := filepath.Join(f.dir, "source")
			testutil.FailErr(t, "seed source", os.Mkdir(src, 0700))
			testutil.FailErr(t, "seed destination", os.Mkdir(dst, 0700))
			testutil.FailErr(t, "seed selected child", os.WriteFile(filepath.Join(dst, "old"), []byte("old"), 0600))
			resolved := projectpaths.Resolved{Root: projectroot.RootRef{Path: f.dir, IsPrimary: true}, ScopeRel: "selected", Abs: dst}
			summary, err := inspectDeleteTree(ctx, nil, tc, resolved, "", memory, true)
			testutil.FailErr(t, "inspect selected tree", err)
			if summary.bytes != 3 {
				t.Fatalf("inspected %d bytes", summary.bytes)
			}
			testutil.FailErr(t, "move inspected tree aside", os.Rename(dst, dst+".saved"))
			testutil.FailErr(t, "install replacement folder", os.Mkdir(dst, 0700))
			testutil.FailErr(t, "install replacement child", os.WriteFile(filepath.Join(dst, "new"), []byte("replacement"), 0600))
			if operation == "move" {
				_, err = renameAgentEntry(ctx, tc, testMutationTarget(src), testMutationTarget(dst), summary, memory)
			} else {
				err = removeAgentTreeWithDrafts(ctx, tc, nothingUnread(dst), testMutationTarget(dst), "selected", summary, memory, nil)
			}
			if err == nil {
				t.Error("accepted replacement tree")
			}
			got, readErr := os.ReadFile(filepath.Join(dst, "new"))
			testutil.FailErr(t, "read replacement child", readErr)
			if string(got) != "replacement" {
				t.Fatalf("replacement changed to %q", got)
			}
			if _, err := os.Stat(src); err != nil {
				t.Fatalf("source moved: %v", err)
			}
		})
	}
}

func renameAgentEntry(ctx context.Context, tctx tools.ToolContext, from, to mutationTarget, summary deleteTreeSummary, memory *toolcontract.ProgramMemory) (entryRename, error) {
	return renameAgentEntryWithDrafts(ctx, tctx, nothingUnread(to.Abs), from, to, summary, memory, ExecutionRevisions{}, projectpaths.Resolved{}, projectpaths.Resolved{}, false)
}

func inspectedTree(t *testing.T, path string) deleteTreeSummary {
	t.Helper()
	id, err := selectedFolder(path)
	testutil.FailErr(t, "identify inspected folder", err)
	return deleteTreeSummary{identity: id}
}

func TestRecaptureKeepsDirectoryInPlaceOfSelectedFile(t *testing.T) {
	f := newWorkerFolderFixture(t)
	target := testMutationTarget(filepath.Join(f.dir, "selected"))
	testutil.FailErr(t, "seed selected file", os.WriteFile(target.Abs, []byte("a"), 0600))
	testutil.FailErr(t, "set selected file aside", os.Rename(target.Abs, target.Abs+".saved"))
	testutil.FailErr(t, "replace file with folder", os.Mkdir(target.Abs, 0700))
	if err := removeAgentPath(t.Context(), f.workerContext(), nothingUnread(target.Abs), target, fseffect.RemoveFile, "", programDoorMemory(t), nil); err == nil {
		t.Fatal("removed replacement")
	}
	if info, err := os.Lstat(target.Abs); err != nil || !info.IsDir() {
		t.Fatalf("replacement folder: %v %v", info, err)
	}
}

type failingStreamSettlement struct {
	sourceeffect.Journal
}

type failingStreamPending struct{}

func (failingStreamSettlement) PrepareEffect(context.Context, sourceeffect.Plan) (sourceeffect.Pending, error) {
	return failingStreamPending{}, nil
}

func (failingStreamPending) ID() string { return "pending-stream-1" }

func (failingStreamPending) Finish(context.Context, *fseffect.PublicationState, error) error {
	return errors.New("post-replace sync failure")
}

func TestApplyPinnedStreamPreservesCommittedResultOnSettlementFailure(t *testing.T) {
	for _, appendMode := range []bool{false, true} {
		name := "replace"
		if appendMode {
			name = "append"
		}
		t.Run(name, func(t *testing.T) {
			f := newPinnedDiskFixture(t, map[string]string{"out.bin": "old\n"})
			f.tctx.Identity.ProjectID = "proj-1"
			f.tctx.Source.SourceMutations = failingStreamSettlement{}
			dest, err := f.revisions.CaptureDestination(t.Context(), f.tctx, "out.bin")
			testutil.FailErr(t, "capture destination", err)

			payload := strings.Repeat("x", readcaps.MaxMutationBytes+1)
			result, err := f.write.Apply(t.Context(), WriteInput{
				Path:        "out.bin",
				Exact:       true,
				Append:      appendMode,
				Source:      strings.NewReader(payload),
				SourceBytes: int64(len(payload)),
				Admission:   WriteExecutionPinned,
				Destination: dest,
			}, f.tctx)
			if err == nil {
				t.Fatal("expected post-replace settlement error")
			}
			wantDisk := payload
			if appendMode {
				wantDisk = "old\n" + payload
			}
			if gotDisk := f.disk(t, "out.bin"); gotDisk != wantDisk {
				t.Fatalf("disk = %q, want %q", gotDisk, wantDisk)
			}
			wantSHA := textfile.SHA256([]byte(wantDisk))
			if !result.Saved || !result.Accepted || result.PublishedSHA256 != wantSHA || result.ResultBytes != len(wantDisk) {
				t.Fatalf("committed write result lost on post-replace error: %+v (want saved=true sha=%s bytes=%d)", result, wantSHA, len(wantDisk))
			}
		})
	}
}
