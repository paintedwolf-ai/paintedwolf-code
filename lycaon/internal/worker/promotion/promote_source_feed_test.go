package promotion

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

type promoteLedgerStub struct {
	mu         sync.Mutex
	records    []sourceledger.RecordInput
	firstWrite []sourceledger.JobPath
}

func (s *promoteLedgerStub) Record(_ context.Context, in sourceledger.RecordInput) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, in)
	return nil
}

type captureFeed struct {
	mu    sync.Mutex
	evs   []api.SourceChange
	kinds []api.SourceWorkspaceKind
}

func (c *captureFeed) SourceChanged(_ context.Context, ev api.SourceChangesEvent) error {
	c.mu.Lock()
	c.evs = append(c.evs, ev.Changes...)
	c.kinds = append(c.kinds, ev.WorkspaceKind)
	c.mu.Unlock()
	return nil
}

func (c *captureFeed) SourceChangedTx(ctx context.Context, _ *sql.Tx, ev api.SourceChangesEvent) error {
	return c.SourceChanged(ctx, ev)
}

func (c *captureFeed) Deliver() {}

func (c *captureFeed) events() []api.SourceChange {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]api.SourceChange(nil), c.evs...)
}

func (c *captureFeed) workspaceKinds() []api.SourceWorkspaceKind {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]api.SourceWorkspaceKind(nil), c.kinds...)
}

func (s *promoteLedgerStub) Prepare(_ context.Context, inputs []sourceledger.RecordInput) (sourceledger.PreparedRecording, error) {
	return preparedCapture(func(ctx context.Context, _ *sql.Tx) (sourceledger.TrackedFile, error) {
		return sourceledger.TrackedFile{}, s.RecordBatch(ctx, inputs)
	}), nil
}

func (s *promoteLedgerStub) RecordBatch(ctx context.Context, inputs []sourceledger.RecordInput) error {
	for _, input := range inputs {
		if err := s.Record(ctx, input); err != nil {
			return err
		}
	}
	return nil
}

func (s *promoteLedgerStub) JobVersionForPath(context.Context, string, string, string, string) (sourceledger.JobVersion, bool, error) {
	return sourceledger.JobVersion{}, false, nil
}
func (s *promoteLedgerStub) JobPathFirstWriteOrder(context.Context, string, string) ([]sourceledger.JobPath, error) {
	return append([]sourceledger.JobPath(nil), s.firstWrite...), nil
}

func TestPromoteOverlayEmitsRootScopeSourceChanges(t *testing.T) {
	ctx := context.Background()
	primary := t.TempDir()
	testutil.FailErr(t, "MkdirAll primary", os.MkdirAll(filepath.Join(primary, "src"), 0o755))
	testutil.FailErr(t, "WriteFile base", os.WriteFile(filepath.Join(primary, "src", "edited.go"), []byte("base\n"), 0o644))
	const rootID = "root-id"
	manager := workspace.NewManager(t.TempDir(), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	roots := []projectroot.RootRef{{
		ID: rootID, Label: "project", Path: primary, IsPrimary: true,
	}}
	binding, _, err := manager.CreateWorkerBranch(ctx, roots, rootID, "job-feed")
	testutil.FailErr(t, "create worker workspace", err)
	overlay := binding.Root
	scope := api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"src/**"}}
	baseline := workspaceBaselinePath(t, overlay)
	testutil.FailErr(t, "MkdirAll", os.MkdirAll(filepath.Join(overlay, "src"), 0o755))
	testutil.FailErr(t, "WriteFile new", os.WriteFile(filepath.Join(overlay, "src", "added.go"), []byte("added\n"), 0o644))
	testutil.FailErr(t, "WriteFile edit", os.WriteFile(filepath.Join(overlay, "src", "edited.go"), []byte("edited\n"), 0o644))

	testutil.FailErr(t, "write discarded file", os.WriteFile(filepath.Join(overlay, "src", "discarded.go"), []byte("discarded\n"), 0o644))

	feed := &captureFeed{}
	t.Cleanup(sourcefeed.Bind(feed))

	task := &api.WorkerTask{
		ID:                    "job-feed",
		ParentSessionID:       "parent-1",
		ProjectID:             testdbseed.DefaultProjectID,
		WorkspacePath:         primary,
		WorkerFolders:         testbaseline.Folders(t, overlay),
		WorkspaceRootID:       rootID,
		WorkspaceBaselinePath: baseline,
		MergeStatus:           api.WorkerMergeStatusPending,
		AgentType:             "implementer",
		Scope:                 &scope,
		Status:                api.WorkerStatusComplete,
	}
	ledger := &promoteLedgerStub{
		// Promotion preserves first-write order.
		firstWrite: []sourceledger.JobPath{
			{RootID: rootID, Path: "src/edited.go"},
			{RootID: rootID, Path: "src/added.go"},
		},
	}
	svc := &worker.MergeService{
		Queue: &mergeQueueStub{task: task}, Branches: &mergeQueueStub{task: task},

		Store:        &mergeStoreStub{},
		Reject:       mergeRejectFmt(t),
		SourceLedger: ledger, SourceHistory: ledger,
	}

	out, err := svc.PromoteOverlay(ctx, "parent-1", "job-feed", api.PromoteOverlayInput{
		ToolCallID: "call-9",
		UserTurn:   4,
		Resolutions: []api.WorkerPromoteResolution{
			{Path: "src/edited.go", Content: "resolved\n"},
			{Path: "src/discarded.go", Action: api.WorkerPromoteResolutionActionDrop},
		},
	})
	testutil.FailErr(t, "PromoteOverlay", err)
	if out.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("status=%q want merged", out.Status)
	}
	assertPromotionSnapshots(t, out)
	for _, kind := range feed.workspaceKinds() {
		if kind != api.SourceWorkspaceKindProject {
			t.Fatalf("promoted workspace kind = %q, want project", kind)
		}
	}

	byPath := map[string][]api.SourceChange{}
	for _, ev := range feed.events() {
		byPath[ev.Path] = append(byPath[ev.Path], ev)
	}
	var paths []string
	for p := range byPath {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	want := []string{"src/added.go", "src/edited.go"}
	if len(paths) != len(want) || paths[0] != want[0] || paths[1] != want[1] {
		t.Fatalf("emitted paths = %v, want %v", paths, want)
	}
	for _, p := range want {
		evs := byPath[p]
		if len(evs) != 1 {
			t.Fatalf("%s emitted %d events, want exactly 1 per landed path", p, len(evs))
		}
		ev := evs[0]
		if ev.WorkerID != "job-feed" {
			t.Fatalf("%s job_id=%q want job-feed", p, ev.WorkerID)
		}
		if ev.Origin != api.SourceChangeOriginAgent {
			t.Fatalf("%s origin=%q want agent", p, ev.Origin)
		}
		if ev.SessionID != "parent-1" {
			t.Fatalf("%s session_id=%q want the coordinator session", p, ev.SessionID)
		}
		if ev.ToolCallID != "call-9" {
			t.Fatalf("%s tool_call_id=%q — promote provenance is how a landed row names its worker", p, ev.ToolCallID)
		}
		if ev.AfterSHA256 == "" {
			t.Fatalf("%s after_sha256 empty — the seen lens compares against it", p)
		}
		if ev.Turn != 4 {
			t.Fatalf("%s turn=%d want 4, the turn its ledger record carries", p, ev.Turn)
		}
	}
	if op := byPath["src/added.go"][0].Op; op != api.SourceChangeOpCreate {
		t.Fatalf("src/added.go op=%q want create", op)
	}
	if op := byPath["src/edited.go"][0].Op; op != api.SourceChangeOpWrite {
		t.Fatalf("src/edited.go op=%q want write", op)
	}

	ledger.mu.Lock()
	defer ledger.mu.Unlock()
	if len(ledger.records) != 2 {
		t.Fatalf("ledger records = %d, want 2", len(ledger.records))
	}
	if ledger.records[0].Path != "src/edited.go" || ledger.records[1].Path != "src/added.go" {
		t.Fatalf("record order = [%s %s], want worker first-write [src/edited.go src/added.go]",
			ledger.records[0].Path, ledger.records[1].Path)
	}
	tx := ledger.records[0].OperationID
	if tx == "" {
		t.Fatal("promote landing must share one operation_id")
	}
	for i, rec := range ledger.records {
		if rec.OperationID != tx {
			t.Fatalf("record[%d] operation_id=%q want shared %q", i, rec.OperationID, tx)
		}
		if rec.Cause != sourceledger.CauseOverlayPromote {
			t.Fatalf("record[%d] cause=%q want %q", i, rec.Cause, sourceledger.CauseOverlayPromote)
		}
		if rec.ToolCallID != "call-9" {
			t.Fatalf("record[%d] tool_call_id=%q want call-9", i, rec.ToolCallID)
		}
		if rec.ToolName != "promote_overlay" {
			t.Fatalf("record[%d] tool_name=%q want promote_overlay", i, rec.ToolName)
		}
		if rec.JobID != "job-feed" {
			t.Fatalf("record[%d] job_id=%q want job-feed", i, rec.JobID)
		}
	}
}

func assertPromotionSnapshots(t *testing.T, out api.WorkerMergeResult) {
	t.Helper()
	if out.OverlayPromotion == nil {
		t.Fatalf("missing promotion snapshots: %#v", out.OverlayPromotion)
	}
	files := out.OverlayPromotion.Files
	if len(files) != 2 {
		t.Fatalf("promotion files = %#v, want two landed files", files)
	}
	edited, added := files[0], files[1]
	if edited.RootID != "root-id" || edited.Path != "src/edited.go" || edited.Before == nil || *edited.Before != "base\n" || edited.After != "resolved\n" {
		t.Fatalf("edited snapshot = %#v, want primary-to-resolved bytes", edited)
	}
	if added.Path != "src/added.go" || added.Before != nil || added.After != "added\n" {
		t.Fatalf("new file snapshot = %#v", added)
	}
}

// mockDocumentSynchronizer records the hold lifecycle a promotion drives.
type mockDocumentSynchronizer struct {
	held      []editordoc.PathRef
	observed  editordoc.PathRef
	hash      string
	synced    []editordoc.PromotedDocumentSync
	res       editordoc.PromotedDocumentResult
	events    []string
	releases  []bool
	committed bool
	onRelease func()
}

func (m *mockDocumentSynchronizer) HoldPromotedDocuments(_ context.Context, _ *project.Project, refs []editordoc.PathRef) (editordoc.PromotedDocumentHold, error) {
	m.held = append(m.held, refs...)
	m.events = append(m.events, "hold")
	return m, nil
}

func (m *mockDocumentSynchronizer) ObserveLanded(_ context.Context, ref editordoc.PathRef, hash string) {
	m.events = append(m.events, "observe")
	m.observed, m.hash = ref, hash
}

func (m *mockDocumentSynchronizer) Stage(_ context.Context, syncs []editordoc.PromotedDocumentSync) map[editordoc.PathRef]editordoc.PromotedDocumentResult {
	m.events = append(m.events, "stage")
	m.synced = append(m.synced, syncs...)
	out := make(map[editordoc.PathRef]editordoc.PromotedDocumentResult, len(syncs))
	for _, req := range syncs {
		out[editordoc.PathRef{RootID: req.RootID, Path: req.Path}] = m.res
	}
	return out
}

func (m *mockDocumentSynchronizer) CommitTx(context.Context, *sql.Tx) error {
	m.events = append(m.events, "commit")
	m.committed = true
	return nil
}

// Release follows the hold contract: only the first call has an effect.
func (m *mockDocumentSynchronizer) Release(_ context.Context, committed bool) {
	if len(m.releases) > 0 {
		return
	}
	m.events = append(m.events, "release")
	m.releases = append(m.releases, committed)
	if m.onRelease != nil {
		m.onRelease()
	}
}

type testProjectStore struct {
	p *project.Project
}

func (s *testProjectStore) Get(_ context.Context, _ string) (*project.Project, error) {
	return s.p, nil
}

type editorSyncPromotion struct {
	svc     *worker.MergeService
	primary string
	rootID  string
	ledger  *promoteLedgerStub
	docs    *mockDocumentSynchronizer
}

func newEditorSyncPromotion(t *testing.T, store *mergeStoreStub) editorSyncPromotion {
	t.Helper()
	ctx := context.Background()
	primary := t.TempDir()
	testutil.FailErr(t, "WriteFile base", os.WriteFile(filepath.Join(primary, "edited.go"), []byte("base\n"), 0o644))
	const rootID = "root-id"
	manager := workspace.NewManager(t.TempDir(), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	roots := []projectroot.RootRef{{
		ID: rootID, Label: "project", Path: primary, IsPrimary: true,
	}}
	binding, _, err := manager.CreateWorkerBranch(ctx, roots, rootID, "job-sync")
	testutil.FailErr(t, "create worker workspace", err)
	overlay := binding.Root
	baseline := workspaceBaselinePath(t, overlay)
	scope := api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"edited.go"}}
	testutil.FailErr(t, "WriteFile edit", os.WriteFile(filepath.Join(overlay, "edited.go"), []byte("promoted\n"), 0o644))

	task := &api.WorkerTask{
		ID:                    "job-sync",
		ParentSessionID:       "parent-coord",
		ProjectID:             testdbseed.DefaultProjectID,
		WorkspacePath:         primary,
		WorkerFolders:         testbaseline.Folders(t, overlay),
		WorkspaceRootID:       rootID,
		WorkspaceBaselinePath: baseline,
		MergeStatus:           api.WorkerMergeStatusPending,
		AgentType:             "implementer",
		Scope:                 &scope,
		Status:                api.WorkerStatusComplete,
	}

	ledger := &promoteLedgerStub{}
	syncStub := &mockDocumentSynchronizer{
		res: editordoc.PromotedDocumentResult{
			DocumentID: "doc-1",
			TextBefore: &sourceledger.TextState{DocumentID: "doc-1", Revision: 1},
			TextAfter:  &sourceledger.TextState{DocumentID: "doc-1", Revision: 2},
		},
	}
	projects := &testProjectStore{p: &project.Project{
		ID:    testdbseed.DefaultProjectID,
		Roots: []project.Root{{ID: rootID, ProjectID: testdbseed.DefaultProjectID, Label: "project", Path: primary, IsPrimary: true}},
	}}
	svc := &worker.MergeService{
		Queue: &mergeQueueStub{task: task}, Branches: &mergeQueueStub{task: task},
		Store:        store,
		Reject:       mergeRejectFmt(t),
		SourceLedger: ledger, SourceHistory: ledger,
		Projects:  projects,
		Documents: syncStub,
	}
	return editorSyncPromotion{svc: svc, primary: primary, rootID: rootID, ledger: ledger, docs: syncStub}
}

func TestPromoteOverlaySynchronizesEditorDocuments(t *testing.T) {
	f := newEditorSyncPromotion(t, &mergeStoreStub{})
	rootID, ledger, syncStub := f.rootID, f.ledger, f.docs
	out, err := f.svc.PromoteOverlay(context.Background(), "parent-coord", "job-sync", api.PromoteOverlayInput{
		ToolCallID: "call-promote-1",
		UserTurn:   3,
	})
	testutil.FailErr(t, "PromoteOverlay", err)
	if out.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("status=%q want merged", out.Status)
	}

	if len(syncStub.synced) != 1 {
		t.Fatalf("expected 1 synced document, got %d", len(syncStub.synced))
	}
	if len(syncStub.held) != 1 || syncStub.held[0] != (editordoc.PathRef{RootID: rootID, Path: "edited.go"}) {
		t.Fatalf("held = %+v", syncStub.held)
	}
	if got := strings.Join(syncStub.events, ","); got != "hold,observe,stage,commit,release" || !syncStub.releases[0] {
		t.Fatalf("hold lifecycle = %s releases=%v", got, syncStub.releases)
	}
	synced := syncStub.synced[0]
	if synced.Path != "edited.go" || synced.JobID != "job-sync" || synced.SessionID != "parent-coord" || synced.Turn != 3 || synced.ToolCallID != "call-promote-1" {
		t.Fatalf("synced mismatch: %+v", synced)
	}

	if len(ledger.records) != 1 {
		t.Fatalf("expected 1 ledger record, got %d", len(ledger.records))
	}
	rec := ledger.records[0]
	if syncStub.observed != syncStub.held[0] || syncStub.hash == "" || syncStub.hash != rec.AfterSHA256 {
		t.Fatalf("editor observed %+v at %q, history recorded %q", syncStub.observed, syncStub.hash, rec.AfterSHA256)
	}
	if rec.TextBefore == nil || rec.TextBefore.Revision != 1 || rec.TextAfter == nil || rec.TextAfter.Revision != 2 {
		t.Fatalf("TextBefore/TextAfter not passed to record: before=%+v after=%+v", rec.TextBefore, rec.TextAfter)
	}
}

func TestFailedPromotionDiscardsEditorImportsAfterRollback(t *testing.T) {
	f := newEditorSyncPromotion(t, &mergeStoreStub{commitErr: errors.New("durable promotion rejected")})
	var diskAtRelease string
	f.docs.onRelease = func() {
		raw, _ := os.ReadFile(filepath.Join(f.primary, "edited.go"))
		diskAtRelease = string(raw)
	}
	if _, err := f.svc.PromoteOverlay(context.Background(), "parent-coord", "job-sync", api.PromoteOverlayInput{}); err == nil {
		t.Fatal("promotion succeeded despite a failed durable commit")
	}
	if len(f.docs.releases) != 1 || f.docs.releases[0] {
		t.Fatalf("editor imports were not discarded: releases=%v events=%v", f.docs.releases, f.docs.events)
	}
	if diskAtRelease != "base\n" {
		t.Fatalf("hold released before the rollback: disk=%q", diskAtRelease)
	}
	if len(f.ledger.records) != 0 {
		t.Fatalf("failed promotion recorded source history: %+v", f.ledger.records)
	}
}

type preparedCapture func(context.Context, *sql.Tx) (sourceledger.TrackedFile, error)

func (p preparedCapture) CommitTx(ctx context.Context, tx *sql.Tx) (sourceledger.TrackedFile, error) {
	return p(ctx, tx)
}
func (p preparedCapture) Close() {}

func bookWorker(t *testing.T, jobID string, count, fileBytes int) (*api.WorkerTask, *worker.MergeService, *mergeStoreStub, *promoteLedgerStub) {
	t.Helper()
	ctx := context.Background()
	primary := t.TempDir()
	const rootID = "root-id"
	manager := workspace.NewManager(t.TempDir(), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	roots := []projectroot.RootRef{{
		ID: rootID, Label: "project", Path: primary, IsPrimary: true,
	}}
	binding, _, err := manager.CreateWorkerBranch(ctx, roots, rootID, jobID)
	testutil.FailErr(t, "create worker branch", err)
	overlay := binding.Root
	scope := api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"books/**"}}
	baseline := workspaceBaselinePath(t, overlay)

	testutil.FailErr(t, "mkdir overlay books", os.MkdirAll(filepath.Join(overlay, "books"), 0o755))
	body := []byte(strings.Repeat("x", fileBytes))
	for i := range count {
		p := filepath.Join(overlay, "books", fmt.Sprintf("book-%02d.txt", i+1))
		testutil.FailErr(t, "write overlay book", os.WriteFile(p, body, 0o644))
	}

	task := &api.WorkerTask{
		ID:                    jobID,
		ParentSessionID:       "parent-1",
		ProjectID:             testdbseed.DefaultProjectID,
		WorkspacePath:         primary,
		WorkerFolders:         testbaseline.Folders(t, overlay),
		WorkspaceRootID:       rootID,
		WorkspaceBaselinePath: baseline,
		MergeStatus:           api.WorkerMergeStatusPending,
		AgentType:             "implementer",
		Scope:                 &scope,
		Status:                api.WorkerStatusComplete,
	}
	ledger := &promoteLedgerStub{}
	store := &mergeStoreStub{}
	svc := &worker.MergeService{
		Queue:         &mergeQueueStub{task: task},
		Branches:      &mergeQueueStub{task: task},
		Store:         store,
		DataDir:       t.TempDir(),
		Reject:        mergeRejectFmt(t),
		SourceLedger:  ledger,
		SourceHistory: ledger,
	}

	return task, svc, store, ledger
}

func TestPromoteLiveFolder(t *testing.T) {
	for _, scenario := range []string{"empty", "one child", "drop all", "rollback", "primary file", "mode changed"} {
		t.Run(scenario, func(t *testing.T) {
			count := 2
			if scenario == "empty" || scenario == "primary file" {
				count = 0
			}
			task, svc, store, ledger := bookWorker(t, "books-worker", count, 7)
			folder := filepath.Join(task.WorkspacePath, "books")
			proposed := filepath.Join(task.WorkspaceRoot, "books")
			testutil.FailErr(t, "set folder mode", os.Chmod(proposed, 0750))
			if scenario == "primary file" {
				testutil.FailErr(t, "write primary", os.WriteFile(folder, []byte("retain"), 0644))
			}
			ctx := t.Context()
			preview, err := svc.PreviewForSession(ctx, task.ParentSessionID, task.ID, "summary", []string{"books"})
			testutil.FailErr(t, "preview folder", err)
			if scenario == "primary file" {
				if len(preview.Conflicts) == 0 {
					t.Fatal("file replacement missing from preview conflicts")
				}
			} else if len(preview.Conflicts) != 0 || !slices.Contains(preview.CleanPaths, "books") {
				t.Fatalf("clean paths %v conflicts %v", preview.CleanPaths, preview.Conflicts)
			}
			in := api.PromoteOverlayInput{}
			switch scenario {
			case "one child", "drop all":
				for _, name := range []string{"books/book-01.txt", "books/book-02.txt"} {
					in.Resolutions = append(in.Resolutions, api.WorkerPromoteResolution{Path: name, Action: api.WorkerPromoteResolutionActionDrop})
					if scenario == "one child" {
						break
					}
				}
			case "rollback":
				store.commitErr = errors.New("reject landing")
			case "mode changed":
				svc.Store = &promotionClaimStore{mergeStoreStub: store, onClaim: func() { testutil.FailErr(t, "change worker directory", os.Chmod(proposed, 0700)) }}
			}
			out, err := svc.PromoteOverlay(ctx, task.ParentSessionID, task.ID, in)
			if scenario == "primary file" {
				if err == nil || store.claimed {
					t.Fatalf("file collision claimed %v, error %v", store.claimed, err)
				}
				assertFileContent(t, folder, "retain")
				return
			}
			if scenario == "rollback" || scenario == "mode changed" {
				if err == nil || !store.released || scenario == "rollback" && !errors.Is(err, store.commitErr) {
					t.Fatalf("release %v, error %v", store.released, err)
				}
			} else {
				testutil.FailErr(t, "land folder", err)
			}
			if scenario == "one child" || scenario == "empty" {
				info, err := os.Stat(folder)
				testutil.FailErr(t, "stat landed folder", err)
				if !info.IsDir() || info.Mode().Perm() != 0750 {
					t.Fatalf("folder mode %s", info.Mode())
				}
				if scenario == "one child" {
					assertFileContent(t, filepath.Join(folder, "book-02.txt"), "xxxxxxx")
					if _, err := os.Stat(filepath.Join(folder, "book-01.txt")); !os.IsNotExist(err) {
						t.Fatalf("dropped child stat %v", err)
					}
					if len(ledger.records) != 1 || ledger.records[0].Path != "books/book-02.txt" {
						t.Fatalf("file records %+v", ledger.records)
					}
					return
				}
			} else if _, err := os.Stat(folder); !os.IsNotExist(err) {
				t.Fatalf("unwanted folder %v, status %s", err, out.Status)
			}
			if len(ledger.records) != 0 {
				t.Fatalf("unexpected file records %+v", ledger.records)
			}
		})
	}
}

func promoteSyntheticFiles(t *testing.T, jobID string, count, fileBytes int) (api.WorkerMergeResult, int) {
	t.Helper()
	ctx := context.Background()
	_, svc, _, _ := bookWorker(t, jobID, count, fileBytes)
	out, err := svc.PromoteOverlay(ctx, "parent-1", jobID, api.PromoteOverlayInput{
		ToolCallID: "call-promote",
		UserTurn:   1,
	})
	testutil.FailErr(t, "PromoteOverlay", err)

	msg := api.Message{
		ID:   "msg-promote",
		Role: api.MessageRoleTool,
		ToolResult: &api.ToolResult{
			Tool:             "promote_overlay",
			ToolCallID:       "call-promote",
			Content:          "promoted",
			OverlayPromotion: out.OverlayPromotion,
		},
	}
	raw, err := json.Marshal(msg)
	testutil.FailErr(t, "marshal stored tool result row", err)
	return out, len(raw)
}

// Helper-level MergeService.PromoteOverlay check (full end-to-end tool +
// transcript persistence proof lives in TestPromoteOverlayStoredTranscriptRowBoundedEndToEnd):
// landing seven large files (each past MaxFileEditBytes) retains no file text,
// counts files_omitted == 7, and projects "7 files changed" on the action card.
func TestPromoteOverlayLargeFilesRowSizeIndependentOfPromotedBytes(t *testing.T) {
	const fileCount = 7
	// Both sizes exceed MaxFileEditBytes while remaining under MaxRevisionContentBytes.
	sizeNearBound := api.MaxFileEditBytes + api.MaxFileEditBytes/2 // 768 KiB (~750 KB)
	sizeTriple := api.MaxFileEditBytes * 3                         // 1.5 MiB

	outNear, rowBytesNear := promoteSyntheticFiles(t, "job-books-near", fileCount, sizeNearBound)
	outTriple, rowBytesTriple := promoteSyntheticFiles(t, "job-books-triple", fileCount, sizeTriple)

	for name, out := range map[string]api.WorkerMergeResult{"near": outNear, "triple": outTriple} {
		if out.OverlayPromotion == nil {
			t.Fatalf("%s: OverlayPromotion is nil, want FilesOmitted=%d", name, fileCount)
		}
		if len(out.OverlayPromotion.Files) != 0 {
			t.Fatalf("%s: retained %d files, want 0", name, len(out.OverlayPromotion.Files))
		}
		if out.OverlayPromotion.FilesOmitted != fileCount {
			t.Fatalf("%s: FilesOmitted = %d, want %d", name, out.OverlayPromotion.FilesOmitted, fileCount)
		}
	}
	if rowBytesNear != rowBytesTriple {
		t.Fatalf("stored row bytes depend on promoted bytes: near=%d triple=%d", rowBytesNear, rowBytesTriple)
	}
	if rowBytesNear >= 16<<10 {
		t.Fatalf("stored row bytes = %d, want < %d", rowBytesNear, 16<<10)
	}
	t.Logf("seven large files promotion: files_omitted=%d held=%d row_bytes_near=%d row_bytes_triple=%d",
		outNear.OverlayPromotion.FilesOmitted, len(outNear.OverlayPromotion.Files), rowBytesNear, rowBytesTriple)

	// Transcript projection folds files_omitted into FileEditsOmitted and ActionFactChanged.
	projected := messageview.TranscriptMessage(api.Message{
		ID:   "msg-promote",
		Role: api.MessageRoleTool,
		ToolResult: &api.ToolResult{
			Tool:             "promote_overlay",
			ToolCallID:       "call-promote",
			Content:          "promoted",
			OverlayPromotion: outNear.OverlayPromotion,
		},
	})
	if projected.ToolResult.FileEditsOmitted != fileCount {
		t.Fatalf("projected FileEditsOmitted = %d, want %d", projected.ToolResult.FileEditsOmitted, fileCount)
	}
	var changed *api.ActionFact
	if projected.ToolResult.Action != nil {
		for i := range projected.ToolResult.Action.Facts {
			if projected.ToolResult.Action.Facts[i].Kind == api.ActionFactChanged {
				changed = &projected.ToolResult.Action.Facts[i]
				break
			}
		}
	}
	if changed == nil || changed.Files != fileCount {
		t.Fatalf("projected action changed fact = %+v, want Files=%d", changed, fileCount)
	}
}

// Landing eight small files (4 KiB each) keeps all eight diffs inline with zero omitted.
func TestPromoteOverlaySmallFilesRetainedInline(t *testing.T) {
	const fileCount = 8
	const smallSize = 4 << 10

	out, _ := promoteSyntheticFiles(t, "job-small-files", fileCount, smallSize)
	if out.OverlayPromotion == nil {
		t.Fatal("OverlayPromotion is nil")
	}
	if len(out.OverlayPromotion.Files) != fileCount || out.OverlayPromotion.FilesOmitted != 0 {
		t.Fatalf("held=%d omitted=%d, want %d and 0", len(out.OverlayPromotion.Files), out.OverlayPromotion.FilesOmitted, fileCount)
	}
}

func TestPromoteLiveTarget(t *testing.T) {
	for _, scenario := range []string{"new empty file", "removed folder", "changed file", "equal file"} {
		t.Run(scenario, func(t *testing.T) {
			count, size := 1, 7
			switch scenario {
			case "new empty file":
				size = 0
			case "removed folder":
				count = 0
			}
			task, svc, store, ledger := bookWorker(t, "job-target", count, size)
			folder := filepath.Join(task.WorkspacePath, "books")
			target := filepath.Join(folder, "book-01.txt")
			testutil.FailErr(t, "create project folder", os.Mkdir(folder, 0755))
			if count > 0 && size > 0 {
				testutil.FailErr(t, "create matching project file", os.WriteFile(target, []byte("xxxxxxx"), 0644))
			}
			svc.Store = &promotionClaimStore{mergeStoreStub: store, onClaim: func() {
				switch scenario {
				case "removed folder":
					testutil.FailErr(t, "remove project folder", os.Remove(folder))
				case "changed file":
					testutil.FailErr(t, "change project file", os.WriteFile(target, []byte("later"), 0644))
				}
			}}
			out, err := svc.PromoteOverlay(t.Context(), task.ParentSessionID, task.ID, api.PromoteOverlayInput{})
			switch scenario {
			case "new empty file", "equal file":
				testutil.FailErr(t, "land worker file", err)
				if out.Status != api.WorkerMergeStatusMerged {
					t.Fatalf("status %v", out.Status)
				}
				assertFileContent(t, target, strings.Repeat("x", size))
			case "removed folder", "changed file":
				if err == nil || !store.released || out.Status == api.WorkerMergeStatusMerged || len(ledger.records) != 0 {
					t.Fatalf("status %s, claimed %v, released %v, records %v, error %v", out.Status, store.claimed, store.released, ledger.records, err)
				}
				if scenario == "changed file" {
					assertFileContent(t, target, "later")
				} else if _, err := os.Stat(folder); !os.IsNotExist(err) {
					t.Fatalf("removed directory stat %v", err)
				}
			}
		})
	}
}

type recordingLedger struct {
	*sourceledger.Store
	mu      sync.Mutex
	records []sourceledger.RecordInput
}

func (r *recordingLedger) Record(_ context.Context, input sourceledger.RecordInput) error {
	r.mu.Lock()
	r.records = append(r.records, input)
	r.mu.Unlock()
	return nil
}

func TestPromoteOverlayPreservesFirstWriteOrderAcrossRoots(t *testing.T) {
	const (
		primaryRootID   = "root-primary"
		secondaryRootID = "root-lib"
		relPath         = "a.txt"
	)
	cases := []struct {
		name  string
		order []sourceledger.JobPath
	}{
		{
			name: "secondary_then_primary",
			order: []sourceledger.JobPath{
				{RootID: secondaryRootID, Path: relPath},
				{RootID: primaryRootID, Path: relPath},
			},
		},
		{
			name: "primary_then_secondary",
			order: []sourceledger.JobPath{
				{RootID: primaryRootID, Path: relPath},
				{RootID: secondaryRootID, Path: relPath},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			primary := t.TempDir()
			secondary := t.TempDir()
			testutil.FailErr(t, "seed primary", os.WriteFile(filepath.Join(primary, relPath), []byte("primary-base\n"), 0o644))
			testutil.FailErr(t, "seed secondary", os.WriteFile(filepath.Join(secondary, relPath), []byte("secondary-base\n"), 0o644))

			roots := []projectroot.RootRef{
				{ID: primaryRootID, Label: "project", Path: primary, IsPrimary: true},
				{ID: secondaryRootID, Label: "lib", Path: secondary, IsPrimary: false},
			}
			jobID := "job-" + tc.name
			manager := workspace.NewManager(t.TempDir(), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
			binding, _, err := manager.CreateWorkerBranch(ctx, roots, primaryRootID, jobID)
			testutil.FailErr(t, "create worker workspace", err)

			baseline := testbaseline.CaptureRoots(t, binding.Root, roots)

			primaryBranchDir, err := projectroot.BranchDirForID(primaryRootID)
			testutil.FailErr(t, "primary branch dir", err)
			secondaryBranchDir, err := projectroot.BranchDirForID(secondaryRootID)
			testutil.FailErr(t, "secondary branch dir", err)

			testutil.FailErr(t, "write primary overlay", os.WriteFile(filepath.Join(binding.Root, primaryBranchDir, relPath), []byte("primary-new\n"), 0o644))
			testutil.FailErr(t, "write secondary overlay", os.WriteFile(filepath.Join(binding.Root, secondaryBranchDir, relPath), []byte("secondary-new\n"), 0o644))

			sqlDB := testdbfixture.Open(t, "store.db")
			testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, primaryRootID, primary)
			testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, secondaryRootID, secondary)
			testdbseed.InsertSession(t, sqlDB, "parent-1", testdbseed.DefaultProjectID)
			testdbseed.InsertWorkerJob(t, sqlDB, jobID, "child-1")
			store := sourceledger.New(sqlDB, filepath.Join(t.TempDir(), "source-content"), sourceledger.Timing{})
			workerBranch, err := sourcebranch.ForWorker(jobID)
			testutil.FailErr(t, "worker branch", err)

			for i, loc := range tc.order {
				body := []byte("primary-new\n")
				if loc.RootID == secondaryRootID {
					body = []byte("secondary-new\n")
				}
				testutil.FailErr(t, "record worker write", store.Record(ctx, sourceledger.RecordInput{
					RecordLocation: sourceledger.RecordLocation{RootID: loc.RootID, Path: loc.Path, EntryKind: sourceledger.EntryKindFile},
					ProjectID:      testdbseed.DefaultProjectID,
					JobID:          jobID,
					BranchID:       workerBranch,
					OperationID:    fmt.Sprintf("op-%d", i),
					Op:             api.SourceChangeOpWrite,
					Origin:         api.SourceChangeOriginAgent,
					After:          body,
				}))
			}

			feed := &captureFeed{}
			t.Cleanup(sourcefeed.Bind(feed))

			scope := api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{relPath, "@lib/" + relPath}}
			task := &api.WorkerTask{
				ID:                    jobID,
				ParentSessionID:       "parent-1",
				ProjectID:             testdbseed.DefaultProjectID,
				WorkspacePath:         primary,
				WorkerFolders:         testbaseline.Folders(t, binding.Root),
				WorkspaceRootID:       primaryRootID,
				WorkspaceBaselinePath: baseline,
				MergeStatus:           api.WorkerMergeStatusPending,
				AgentType:             "implementer",
				Scope:                 &scope,
				Status:                api.WorkerStatusComplete,
			}
			rec := &recordingLedger{Store: store}
			svc := &worker.MergeService{
				Queue:         &mergeQueueStub{task: task},
				Branches:      &mergeQueueStub{task: task},
				Store:         &mergeStoreStub{},
				Reject:        mergeRejectFmt(t),
				SourceLedger:  rec,
				SourceHistory: store.Walk,
			}

			out, err := svc.PromoteOverlay(ctx, "parent-1", jobID, api.PromoteOverlayInput{
				ToolCallID: "call-cross-root",
				UserTurn:   1,
			})
			testutil.FailErr(t, "PromoteOverlay", err)
			if out.Status != api.WorkerMergeStatusMerged {
				t.Fatalf("status=%q want merged", out.Status)
			}

			gotPrimary, err := os.ReadFile(filepath.Join(primary, relPath))
			testutil.FailErr(t, "read primary", err)
			if string(gotPrimary) != "primary-new\n" {
				t.Fatalf("primary bytes = %q, want %q", gotPrimary, "primary-new\n")
			}
			gotSecondary, err := os.ReadFile(filepath.Join(secondary, relPath))
			testutil.FailErr(t, "read secondary", err)
			if string(gotSecondary) != "secondary-new\n" {
				t.Fatalf("secondary bytes = %q, want %q", gotSecondary, "secondary-new\n")
			}

			rec.mu.Lock()
			gotRecords := make([]sourceledger.JobPath, len(rec.records))
			for i, r := range rec.records {
				gotRecords[i] = sourceledger.JobPath{RootID: r.RootID, Path: r.Path}
			}
			rec.mu.Unlock()
			if len(gotRecords) != len(tc.order) || gotRecords[0] != tc.order[0] || gotRecords[1] != tc.order[1] {
				t.Fatalf("ledger record order = %+v, want %+v", gotRecords, tc.order)
			}

			evs := feed.events()
			gotChanges := make([]sourceledger.JobPath, len(evs))
			for i, ev := range evs {
				gotChanges[i] = sourceledger.JobPath{RootID: ev.RootID, Path: ev.Path}
			}
			if len(gotChanges) != len(tc.order) || gotChanges[0] != tc.order[0] || gotChanges[1] != tc.order[1] {
				t.Fatalf("source feed order = %+v, want %+v", gotChanges, tc.order)
			}

			if out.OverlayPromotion == nil || len(out.OverlayPromotion.Files) != len(tc.order) {
				t.Fatalf("promotion snapshots = %+v, want %d files", out.OverlayPromotion, len(tc.order))
			}
			for i, wantLoc := range tc.order {
				snap := out.OverlayPromotion.Files[i]
				if snap.RootID != wantLoc.RootID || snap.Path != wantLoc.Path {
					t.Fatalf("snapshot[%d] = (%s, %s), want (%s, %s)", i, snap.RootID, snap.Path, wantLoc.RootID, wantLoc.Path)
				}
			}
		})
	}
}
