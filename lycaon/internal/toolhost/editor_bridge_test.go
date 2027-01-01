package toolhost

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythondocuments/documentstest"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

type pythonEditorDocsStub struct {
	mu      sync.Mutex
	docs    map[string]*tools.EditorDocumentText
	pubErr  error
	applied int
}

func newPythonEditorDocsStub() *pythonEditorDocsStub {
	return &pythonEditorDocsStub{docs: make(map[string]*tools.EditorDocumentText)}
}

func (s *pythonEditorDocsStub) OpenDocument(_ context.Context, _ string, _ sourcebranch.ID, rootID, path string) (tools.EditorDocumentText, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, ok := s.docs[rootID+"/"+path]
	if !ok {
		return tools.EditorDocumentText{}, false, nil
	}
	return *doc, true, nil
}

func (s *pythonEditorDocsStub) ApplyAgentEdit(_ context.Context, _ string, edit tools.EditorDocumentEdit) (tools.EditorDocumentApplied, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, doc := range s.docs {
		if doc.ID != edit.DocumentID {
			continue
		}
		if edit.Pin != nil && edit.Pin.Revision != 0 && edit.Pin.Revision != doc.Revision {
			return tools.EditorDocumentApplied{}, tools.ErrEditorExecutionConflict
		}
		if s.pubErr != nil {
			return tools.EditorDocumentApplied{Document: *doc, PublicationError: s.pubErr}, nil
		}
		doc.Revision++
		doc.Text = edit.Content
		doc.IsItsFile = true
		s.applied++
		return tools.EditorDocumentApplied{Document: *doc, Saved: true}, nil
	}
	return tools.EditorDocumentApplied{}, tools.ErrEditorDocumentMoved
}

func (*pythonEditorDocsStub) FreezeAgentReads(string, string) map[string]documentcore.ReadBasis {
	return nil
}
func (*pythonEditorDocsStub) RememberAgentRead(string, string, tools.EditorDocumentText) {}
func (*pythonEditorDocsStub) RememberAgentReadSpans(string, string, tools.EditorDocumentText, []documentcore.LineSpan) {
}
func (*pythonEditorDocsStub) RememberAgentReadBytes(string, string, tools.EditorDocumentText, documentcore.ReadSource, int64, int64) {
}
func (*pythonEditorDocsStub) AdvanceAgentRead(string, string, *tools.AgentReadBases, tools.EditorDocumentEdit, tools.EditorDocumentText) {
}
func (*pythonEditorDocsStub) AgentReadBase(context.Context, string, string, string, *tools.AgentReadBases) (tools.EditorDocumentText, error) {
	return tools.EditorDocumentText{}, tools.ErrEditorReadRequired
}
func (s *pythonEditorDocsStub) PreviewAgentEdits(_ context.Context, _ string, edits []tools.EditorDocumentEdit) ([]tools.EditorDocumentPreview, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]tools.EditorDocumentPreview, len(edits))
	for i, edit := range edits {
		for _, doc := range s.docs {
			if doc.ID == edit.DocumentID {
				out[i] = tools.EditorDocumentPreview{Before: *doc, After: edit.Content}
			}
		}
		if out[i].Before.ID == "" {
			return nil, tools.ErrEditorDocumentMoved
		}
	}
	return out, nil
}
func (*pythonEditorDocsStub) VisitUnsavedDocuments(context.Context, string, sourcebranch.ID, string, string, bool, func(tools.EditorDocumentState) error) error {
	return nil
}
func (*pythonEditorDocsStub) DocumentRevisions(context.Context, string) (map[string]int64, error) {
	return nil, nil
}
func (*pythonEditorDocsStub) FirstTextSince(context.Context, string, string, int64, string) (int64, bool, error) {
	return 0, false, nil
}
func (*pythonEditorDocsStub) RetainRevision(context.Context, string, string, int64) error { return nil }
func (*pythonEditorDocsStub) SaveForAgentOperation(context.Context, string, sourcebranch.ID, string, string, bool, tools.EditorAgentCall) error {
	return nil
}
func (s *pythonEditorDocsStub) DraftFile(_ context.Context, _, documentID string, revision int64) (tools.EditorDraftFile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, doc := range s.docs {
		if doc.ID == documentID && (revision == 0 || doc.Revision == revision) {
			return tools.EditorDraftFile{Document: *doc, Content: doc.Text, Bytes: []byte(doc.Text)}, nil
		}
	}
	return tools.EditorDraftFile{}, tools.ErrEditorDocumentMoved
}
func (*pythonEditorDocsStub) SaveForAgentLaunch(context.Context, string, sourcebranch.ID, tools.EditorAgentCall, func(string, int64) bool) (tools.EditorLaunchSave, error) {
	return tools.EditorLaunchSave{}, nil
}
func (*pythonEditorDocsStub) DirtyDocuments(context.Context, string, sourcebranch.ID) ([]tools.EditorDocumentPath, error) {
	return nil, nil
}
func (*pythonEditorDocsStub) VisitAgentPublications(context.Context, string, sourcebranch.ID, string, int, string, func(tools.EditorDocumentPublicationCandidate) error) error {
	return nil
}

func openAndWriteOverlay(t *testing.T, ctx context.Context, overlay *pythondocuments.OverlayAdapter, relPath string, data []byte) {
	t.Helper()
	f, errno := overlay.Open(ctx, pythonruntime.OpenRequest{
		Path:  relPath,
		Flags: pythonruntime.OpenRead | pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
	})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("open %s: %v", relPath, errno)
	}
	if _, werr := f.Write(data); werr != pythonruntime.ErrnoSuccess {
		t.Fatalf("write %s: %v", relPath, werr)
	}
	_ = f.Close()
}

// TestEditorBridgeAndMutationDoorA15A16 covers A15 (disk text edit, unsaved
// open-document edit, and binary PDF in one run) and A16 (live editor conflict
// and publication error record no edit).
func TestEditorBridgeAndMutationDoorA15A16(t *testing.T) {
	ctx := context.Background()

	t.Run("A15 disk text edit, unsaved editor draft edit, and PDF write", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "seed disk.txt", os.WriteFile(filepath.Join(dir, "disk.txt"), []byte("disk-v1\n"), 0o644))
		testutil.FailErr(t, "seed draft.txt", os.WriteFile(filepath.Join(dir, "draft.txt"), []byte("saved-on-disk\n"), 0o644))

		docs := newPythonEditorDocsStub()
		docs.docs["r1/draft.txt"] = &tools.EditorDocumentText{
			ID:       "doc-draft",
			RootID:   "r1",
			Path:     "draft.txt",
			Revision: 5,
			Text:     "unsaved-buffer-v1\n",
		}

		out := &tools.ToolInvocationOut{}
		tc := tools.ToolContext{
			Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: "sess-1", ToolCallID: "call-a15"},
			Source: tools.InvocationSource{
				SourceWorkspaceKind: api.SourceWorkspaceKindProject,
				ActiveRootID:        "r1",
				Roots:               []projectroot.RootRef{{ID: "r1", Label: "workspace", Path: dir}},
				EditorDocuments:     docs,
			},
			Effects: tools.InvocationEffects{Out: out},
		}

		roots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}}
		bridge := newEditorDocumentsBridge(t.Context(), tc, roots)
		door := native.NewPythonMutationDoor(tc, roots)
		store := pythondocuments.NewHostDocumentStore(roots, bridge, door)
		overlay := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
			ExecutionID: "exec-a15",
			Store:       store,
			Roots:       []pythondocuments.RootSpec{{ID: "r1", Label: "workspace", Default: true}},
		})

		openAndWriteOverlay(t, ctx, overlay, "disk.txt", []byte("disk-v2\n"))
		openAndWriteOverlay(t, ctx, overlay, "draft.txt", []byte("unsaved-buffer-v2\n"))
		openAndWriteOverlay(t, ctx, overlay, "report.pdf", []byte("%PDF-1.4\n%\xe2\xe3\xcf\xd3\n\x00stream\n%%EOF\n"))

		report, err := documentstest.Publish(ctx, overlay)
		testutil.FailErr(t, "settle A15", err)
		if len(report.Published) != 3 {
			t.Fatalf("published = %d, want 3 files (disk, draft, pdf): %+v", len(report.Published), report.Published)
		}

		if len(out.FileEdits) != 2 {
			t.Fatalf("file edits = %+v, want 2 text edits (PDF excluded)", out.FileEdits)
		}
		byPath := map[string]api.FileEditSnapshot{}
		for _, edit := range out.FileEdits {
			byPath[edit.Path] = edit
		}
		if edit := byPath["disk.txt"]; edit.RootID != "r1" || edit.Before == nil || *edit.Before != "disk-v1\n" || edit.After != "disk-v2\n" || edit.Deleted {
			t.Fatalf("disk.txt edit = %+v", edit)
		}
		if edit := byPath["draft.txt"]; edit.RootID != "r1" || edit.Before == nil || *edit.Before != "unsaved-buffer-v1\n" || edit.After != "unsaved-buffer-v2\n" || edit.Deleted {
			t.Fatalf("draft.txt edit = %+v", edit)
		}
		if _, hasPDF := byPath["report.pdf"]; hasPDF {
			t.Fatalf("PDF must not appear in file edits: %+v", out.FileEdits)
		}
	})

	t.Run("existing empty open document preserves Created=false while absent empty document projects Created=true", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "seed empty.txt", os.WriteFile(filepath.Join(dir, "empty.txt"), []byte{}, 0o644))

		docs := newPythonEditorDocsStub()
		docs.docs["r1/empty.txt"] = &tools.EditorDocumentText{
			ID:        "doc-empty",
			RootID:    "r1",
			Path:      "empty.txt",
			Revision:  1,
			Text:      "",
			IsItsFile: true,
		}
		docs.docs["r1/absent.txt"] = &tools.EditorDocumentText{
			ID:       "doc-absent",
			RootID:   "r1",
			Path:     "absent.txt",
			Revision: 1,
			Text:     "",
			Absent:   true,
		}
		out := &tools.ToolInvocationOut{}
		tc := tools.ToolContext{
			Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: "sess-1", ToolCallID: "call-empty"},
			Source: tools.InvocationSource{
				SourceWorkspaceKind: api.SourceWorkspaceKindProject,
				ActiveRootID:        "r1",
				Roots:               []projectroot.RootRef{{ID: "r1", Label: "workspace", Path: dir}},
				EditorDocuments:     docs,
			},
			Effects: tools.InvocationEffects{Out: out},
		}
		bridge := newEditorDocumentsBridge(t.Context(), tc, []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}})
		_, handled, err := bridge.PublishDraft(ctx, "", "r1", "", "empty.txt", documentVersion(t, "doc-empty", 1, false), []byte("filled\n"), func() {})
		testutil.FailErr(t, "publish empty.txt", err)
		if !handled {
			t.Fatal("expected empty.txt to be handled by editor bridge")
		}
		_, handled, err = bridge.PublishDraft(ctx, "", "r1", "", "absent.txt", documentVersion(t, "doc-absent", 1, true), []byte("created\n"), func() {})
		testutil.FailErr(t, "publish absent.txt", err)
		if !handled {
			t.Fatal("expected absent.txt to be handled by editor bridge")
		}

		projected := messageview.TranscriptMessage(api.Message{
			ID:   "msg-editor",
			Role: api.MessageRoleTool,
			ToolResult: &api.ToolResult{
				ToolCallID: "call-empty",
				Tool:       "python",
				FileEdits:  out.FileEdits,
			},
		})
		previews := projected.ToolResult.FileEditPreviews
		if len(previews) != 2 {
			t.Fatalf("previews = %+v, want 2", previews)
		}
		if previews[0].Path != "empty.txt" || previews[0].Created {
			t.Fatalf("empty.txt preview = %+v, want Created=false", previews[0])
		}
		if previews[1].Path != "absent.txt" || !previews[1].Created {
			t.Fatalf("absent.txt preview = %+v, want Created=true", previews[1])
		}
	})
}

func TestEditorBridgeA16ConflictAndPublicationError(t *testing.T) {
	ctx := context.Background()

	t.Run("A16 live editor conflict and publication error record no edit", func(t *testing.T) {
		for _, tcCase := range []struct {
			name     string
			conflict bool
			pubErr   error
		}{
			{name: "revision conflict with live editor", conflict: true},
			{name: "editor publication error", pubErr: errors.New("save failed")},
		} {
			t.Run(tcCase.name, func(t *testing.T) {
				dir := t.TempDir()
				testutil.FailErr(t, "seed draft.txt", os.WriteFile(filepath.Join(dir, "draft.txt"), []byte("saved\n"), 0o644))

				docs := newPythonEditorDocsStub()
				docs.pubErr = tcCase.pubErr
				docs.docs["r1/draft.txt"] = &tools.EditorDocumentText{
					ID:       "doc-draft",
					RootID:   "r1",
					Path:     "draft.txt",
					Revision: 3,
					Text:     "user-v1\n",
				}
				out := &tools.ToolInvocationOut{}
				tc := tools.ToolContext{
					Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: "sess-1", ToolCallID: "call-a16"},
					Source: tools.InvocationSource{
						SourceWorkspaceKind: api.SourceWorkspaceKindProject,
						ActiveRootID:        "r1",
						Roots:               []projectroot.RootRef{{ID: "r1", Label: "workspace", Path: dir}},
						EditorDocuments:     docs,
					},
					Effects: tools.InvocationEffects{Out: out},
				}

				roots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}}
				store := pythondocuments.NewHostDocumentStore(roots, newEditorDocumentsBridge(t.Context(), tc, roots), native.NewPythonMutationDoor(tc, roots))
				overlay := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
					ExecutionID: "exec-a16",
					Store:       store,
					Roots:       []pythondocuments.RootSpec{{ID: "r1", Label: "workspace", Default: true}},
				})

				openAndWriteOverlay(t, ctx, overlay, "draft.txt", []byte("python-edit\n"))
				if tcCase.conflict {
					docs.mu.Lock()
					docs.docs["r1/draft.txt"].Revision = 4
					docs.docs["r1/draft.txt"].Text = "user-v2\n"
					docs.mu.Unlock()
				}

				report, err := documentstest.Publish(ctx, overlay)
				if err == nil {
					t.Fatal("expected settlement error")
				}
				if tcCase.conflict {
					var conflictErr *pythondocuments.RevisionConflictError
					if !errors.As(err, &conflictErr) {
						t.Fatalf("expected typed RevisionConflictError, got %T: %v", err, err)
					}
					if conflictErr.Conflict.Target.RootID != "r1" || conflictErr.Conflict.Target.RelPath != "draft.txt" ||
						!strings.HasPrefix(conflictErr.Conflict.ExpectedRevision, "doc=doc-draft|rev=3|sha256=") ||
						!strings.HasPrefix(conflictErr.Conflict.ActualRevision, "doc=doc-draft|rev=4|sha256=") {
						t.Fatalf("conflict identity/revisions mismatch: %+v", conflictErr.Conflict)
					}
					if report == nil || len(report.Conflicts) != 1 || report.Conflicts[0] != conflictErr.Conflict {
						t.Fatalf("expected 1 matching settlement conflict, got report=%+v want=%+v", report, conflictErr.Conflict)
					}
				}
				if tcCase.pubErr != nil && !errors.Is(err, tcCase.pubErr) {
					t.Fatalf("expected publication error %v, got %v", tcCase.pubErr, err)
				}
				if len(out.FileEdits) != 0 {
					t.Fatalf("recorded edits on failed editor publish: %+v", out.FileEdits)
				}
				wantLive := "user-v1\n"
				if tcCase.conflict {
					wantLive = "user-v2\n"
				}
				docs.mu.Lock()
				gotLive := docs.docs["r1/draft.txt"].Text
				docs.mu.Unlock()
				if gotLive != wantLive {
					t.Fatalf("live editor text = %q, want %q", gotLive, wantLive)
				}
				diskBytes, readErr := os.ReadFile(filepath.Join(dir, "draft.txt"))
				testutil.FailErr(t, "read disk draft.txt after failed settle", readErr)
				if string(diskBytes) != "saved\n" {
					t.Fatalf("disk draft.txt modified on failed settle: %q", string(diskBytes))
				}
			})
		}
	})
}

type bundledToolPythonRunner struct{}

func (bundledToolPythonRunner) ExecuteCommand(ctx context.Context, req command.PythonExecutionRequest) (command.PythonExecutionResponse, error) {
	roots := []pythondocuments.HostRootConfig{{ID: req.RootID, Dir: req.RootPath, ReadOnly: req.ReadOnly}}
	store := pythondocuments.NewHostDocumentStore(
		roots,
		newEditorDocumentsBridge(ctx, req.ToolCtx, roots),
		native.NewPythonMutationDoor(req.ToolCtx, roots),
	)
	overlay := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
		ExecutionID: "exec-bundled-a17",
		Store:       store,
		Roots:       []pythondocuments.RootSpec{{ID: req.RootID, Label: "workspace", Default: true, ReadOnly: req.ReadOnly}},
	})
	f, errno := overlay.Open(ctx, pythonruntime.OpenRequest{
		Path:  "notes.txt",
		Flags: pythonruntime.OpenRead | pythonruntime.OpenWrite | pythonruntime.OpenTruncate,
	})
	if errno != pythonruntime.ErrnoSuccess {
		return command.PythonExecutionResponse{ExitCode: 1}, errors.New("open failed")
	}
	if _, werr := f.Write([]byte("edited-by-pytest\n")); werr != pythonruntime.ErrnoSuccess {
		return command.PythonExecutionResponse{ExitCode: 1}, errors.New("write failed")
	}
	_ = f.Close()
	if _, err := documentstest.Publish(ctx, overlay); err != nil {
		return command.PythonExecutionResponse{ExitCode: 1}, err
	}
	return command.PythonExecutionResponse{ExitCode: 0, Stdout: "1 passed\n"}, nil
}

// TestCommandBundledToolFileEditCaptureA17 verifies that a bundled Python tool
// run through `command` records its landed text edit on that command call once.
func TestCommandBundledToolFileEditCaptureA17(t *testing.T) {
	f := newCaptureFixture(t)
	f.Runtime.PortablePython = bundledToolPythonRunner{}
	f.seed(t, f.Dir, "notes.txt", "before-pytest\n")

	out := f.run(t, `pytest`)
	if len(out.FileEdits) != 1 {
		t.Fatalf("command file edits = %+v, want exactly 1 edit", out.FileEdits)
	}
	edit := out.FileEdits[0]
	if edit.RootID != "r1" || edit.Path != "notes.txt" || edit.Before == nil || *edit.Before != "before-pytest\n" || edit.After != "edited-by-pytest\n" || edit.Deleted {
		t.Fatalf("command file edit = %+v", edit)
	}
}

type replayingEditorDocsStub struct {
	pythonEditorDocsStub
	applied map[string]tools.EditorDocumentApplied
}

func (s *replayingEditorDocsStub) PreviewAgentEdits(ctx context.Context, projectID string, edits []tools.EditorDocumentEdit) ([]tools.EditorDocumentPreview, error) {
	out, err := s.pythonEditorDocsStub.PreviewAgentEdits(ctx, projectID, edits)
	for i := range out {
		_, out[i].Accepted = s.applied[edits[i].OperationID]
	}
	return out, err
}

func (s *replayingEditorDocsStub) ApplyAgentEdit(_ context.Context, _ string, edit tools.EditorDocumentEdit) (tools.EditorDocumentApplied, error) {
	if s.applied == nil {
		s.applied = map[string]tools.EditorDocumentApplied{}
	}
	for k, doc := range s.docs {
		if doc.ID != edit.DocumentID {
			continue
		}
		if original, ok := s.applied[edit.OperationID]; ok {
			original.Document = *doc
			original.Replayed = true
			return original, nil
		}
		doc.Revision++
		doc.Text = edit.Content
		doc.IsItsFile = true
		doc.Absent = false
		s.docs[k] = doc
		doc.BaseSHA256 = pythondocuments.SHA256Hex([]byte(doc.Text))
		s.applied[edit.OperationID] = tools.EditorDocumentApplied{
			Document:          *doc,
			Saved:             true,
			CommittedRevision: doc.Revision,
			CommittedSHA256:   doc.BaseSHA256,
		}
		return s.applied[edit.OperationID], nil
	}
	return tools.EditorDocumentApplied{}, tools.ErrEditorDocumentMoved
}

// documentVersion is the version of an open document that a program found.
func documentVersion(t *testing.T, id string, revision int64, absent bool) pythondocuments.DocumentVersion {
	t.Helper()
	version, ok := pythondocuments.DocumentRevision{RootID: "r1", DocumentID: id, Version: revision, Absent: absent}.Document()
	if !ok {
		t.Fatalf("%s@%d is not a document version", id, revision)
	}
	return version
}

// TestEditorBridgeReplayUsesOriginalRevisionAndRecordsSingleFileEdit verifies
// that replaying PublishDraft with the same OperationID after an intervening
// edit returns the original CommittedRevision (not the intervening writer's
// revision) and records exactly one FileEdit.
func TestEditorBridgeReplayUsesOriginalRevisionAndRecordsSingleFileEdit(t *testing.T) {
	dir := t.TempDir()
	docs := &replayingEditorDocsStub{
		pythonEditorDocsStub: pythonEditorDocsStub{
			docs: map[string]*tools.EditorDocumentText{
				"r1/a.txt": {ID: "doc-a", RootID: "r1", Path: "a.txt", Revision: 1, Text: "v1\n"},
			},
		},
	}
	out := &tools.ToolInvocationOut{}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: "sess-1", UserTurn: 1, ToolCallID: "call-1"},
		Source: tools.InvocationSource{
			SourceWorkspaceKind: api.SourceWorkspaceKindProject,
			ProjectSourceBranch: sourcebranch.Trunk,
			ActiveRootID:        "r1",
			Roots:               []projectroot.RootRef{{ID: "r1", Label: "workspace", Path: dir}},
			EditorDocuments:     docs,
		},
		Effects: tools.InvocationEffects{Out: out},
	}
	bridge := newEditorDocumentsBridge(t.Context(), tc, []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}})
	base := documentVersion(t, "doc-a", 1, false)
	opID := "op-deterministic-1"

	rev1, handled, err := bridge.PublishDraft(t.Context(), opID, "r1", "", "a.txt", base, []byte("v2\n"), func() {})
	testutil.FailErr(t, "initial PublishDraft", err)
	if !handled || rev1.Version != 2 {
		t.Fatalf("initial rev = %+v (handled=%t), want rev 2", rev1, handled)
	}
	if len(out.FileEdits) != 1 {
		t.Fatalf("initial FileEdits = %d, want 1", len(out.FileEdits))
	}

	// Simulate an intervening edit advancing the live document to revision 3.
	intervening := docs.docs["r1/a.txt"]
	intervening.Revision = 3
	intervening.Text = "v3-by-other\n"
	intervening.BaseSHA256 = pythondocuments.SHA256Hex([]byte(intervening.Text))
	docs.docs["r1/a.txt"] = intervening

	// Replay with the same opID must return original rev "2" and NOT append a second FileEdit.
	revReplay, handled, err := bridge.PublishDraft(t.Context(), opID, "r1", "", "a.txt", base, []byte("v2\n"), func() {})
	testutil.FailErr(t, "replay PublishDraft", err)
	if !handled || revReplay != rev1 || rev1.DiskSHA256 == "" {
		t.Fatalf("replay rev = %+v (handled=%t), want original %+v", revReplay, handled, rev1)
	}
	if len(out.FileEdits) != 1 {
		t.Fatalf("replay appended duplicate FileEdit: got %d, want 1", len(out.FileEdits))
	}
}

// TestEditorBridgePinnedIDAndClosedDocumentInterval verifies that PublishDraft
// compares the pinned baseRev.DocumentID against the live OpenDocument ID and
// refuses to apply to a replacement document (even with the same revision and
// base) or a closed document.
func TestEditorBridgePinnedIDAndClosedDocumentInterval(t *testing.T) {
	dir := t.TempDir()
	docs := &replayingEditorDocsStub{
		pythonEditorDocsStub: pythonEditorDocsStub{
			docs: map[string]*tools.EditorDocumentText{
				"r1/a.txt": {ID: "doc-replacement", RootID: "r1", Path: "a.txt", Revision: 1, Text: "v1\n"},
			},
		},
	}
	out := &tools.ToolInvocationOut{}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: "sess-1", UserTurn: 1, ToolCallID: "call-1"},
		Source: tools.InvocationSource{
			SourceWorkspaceKind: api.SourceWorkspaceKindProject,
			ProjectSourceBranch: sourcebranch.Trunk,
			ActiveRootID:        "r1",
			Roots:               []projectroot.RootRef{{ID: "r1", Label: "workspace", Path: dir}},
			EditorDocuments:     docs,
		},
		Effects: tools.InvocationEffects{Out: out},
	}
	bridge := newEditorDocumentsBridge(t.Context(), tc, []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}})
	pinnedBase := documentVersion(t, "doc-orig", 1, false)

	// Replacement document with the same revision and base must NOT receive the edit.
	_, handled, err := bridge.PublishDraft(t.Context(), "op-pin-1", "r1", "", "a.txt", pinnedBase, []byte("v2\n"), func() {})
	testutil.FailErr(t, "replacement PublishDraft", err)
	if handled {
		t.Fatal("expected handled=false when live document ID differs from pinned baseRev.DocumentID")
	}
	if docs.docs["r1/a.txt"].Text != "v1\n" {
		t.Fatalf("replacement document was mutated: got %q, want v1\\n", docs.docs["r1/a.txt"].Text)
	}
	if len(out.FileEdits) != 0 {
		t.Fatalf("expected 0 FileEdits on replacement refusal, got %d", len(out.FileEdits))
	}

	// Closed document in the lookup->dispatch interval must return handled=false without error.
	delete(docs.docs, "r1/a.txt")
	_, handled, err = bridge.PublishDraft(t.Context(), "op-pin-2", "r1", "", "a.txt", pinnedBase, []byte("v2\n"), func() {})
	testutil.FailErr(t, "closed PublishDraft", err)
	if handled {
		t.Fatal("expected handled=false when document closed before dispatch")
	}
}

// TestEditorBridgeCreateConflictAndBinaryToText verifies through the real
// HostDocumentStore + editorDocumentsBridge + PythonMutationDoor that:
//  1. creating a new file in Python fails with a conflict if a person saves
//     their own file at that path before settlement (leaving the person's file intact);
//  2. a file that started as binary on disk and became an open text file saved
//     by a person before settlement also fails with a conflict.
func TestEditorBridgeCreateConflictAndBinaryToText(t *testing.T) {
	runCase := func(t *testing.T, relPath string, initialBytes []byte) {
		t.Helper()
		ctx := t.Context()
		dir := t.TempDir()
		full := filepath.Join(dir, relPath)
		if initialBytes != nil {
			testutil.FailErr(t, "seed initial file", os.WriteFile(full, initialBytes, 0o600))
		}
		docs := &pythonEditorDocsStub{docs: map[string]*tools.EditorDocumentText{}}
		out := &tools.ToolInvocationOut{}
		tc := tools.ToolContext{
			Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: "sess-1", UserTurn: 1, ToolCallID: "call-1"},
			Source: tools.InvocationSource{
				SourceWorkspaceKind: api.SourceWorkspaceKindProject,
				ProjectSourceBranch: sourcebranch.Trunk,
				ActiveRootID:        "r1",
				Roots:               []projectroot.RootRef{{ID: "r1", Label: "workspace", Path: dir}},
				EditorDocuments:     docs,
			},
			Effects: tools.InvocationEffects{Out: out},
		}
		roots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}}
		store := pythondocuments.NewHostDocumentStore(
			roots,
			newEditorDocumentsBridge(ctx, tc, roots),
			native.NewPythonMutationDoor(tc, roots),
		)
		overlay := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
			ExecutionID: "exec-conflict",
			Store:       store,
			Roots:       []pythondocuments.RootSpec{{ID: "r1", Label: "workspace", Default: true}},
		})

		f, errno := overlay.Open(ctx, pythonruntime.OpenRequest{
			Path:  relPath,
			Flags: pythonruntime.OpenRead | pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("overlay.Open(%q) errno=%v", relPath, errno)
		}
		if _, werr := f.Write([]byte("from-python\n")); werr != pythonruntime.ErrnoSuccess {
			t.Fatalf("overlay write errno=%v", werr)
		}
		_ = f.Close()

		// Before settlement, a person opens and saves their own text file at relPath.
		personBytes := []byte("from-person\n")
		testutil.FailErr(t, "person save", os.WriteFile(full, personBytes, 0o600))
		docs.mu.Lock()
		docs.docs["r1/"+relPath] = &tools.EditorDocumentText{
			ID:         "doc-person",
			RootID:     "r1",
			Path:       relPath,
			Revision:   1,
			Text:       string(personBytes),
			BaseSHA256: pythondocuments.SHA256Hex(personBytes),
		}
		docs.mu.Unlock()

		report, err := documentstest.Publish(ctx, overlay)
		var conflict *pythondocuments.RevisionConflictError
		if !errors.As(err, &conflict) && (report == nil || len(report.Failed) != 1 || report.Failed[0].Reason != pythonruntime.FileChangeConflict) {
			t.Fatalf("expected revision conflict: report=%+v err=%v", report, err)
		}
		got, err := os.ReadFile(full)
		testutil.FailErr(t, "read disk after conflict", err)
		if string(got) != string(personBytes) {
			t.Fatalf("person file overwritten: got %q, want %q", got, personBytes)
		}
		if docs.applied != 0 {
			t.Fatalf("editor document was mutated (%d applies), want 0", docs.applied)
		}
	}

	t.Run("create_conflict_person_saves_meanwhile", func(t *testing.T) {
		runCase(t, "notes.txt", nil)
	})
	t.Run("binary_at_start_text_at_end", func(t *testing.T) {
		runCase(t, "blob.dat", []byte{0x00, 0x01, 0x02, 0xff, 0xfe})
	})
}

type mergingEditorDocsStub struct {
	pythonEditorDocsStub
	saved       bool
	mergedText  string
	lastBaseSHA string
}

func (s *mergingEditorDocsStub) ApplyAgentEdit(_ context.Context, _ string, edit tools.EditorDocumentEdit) (tools.EditorDocumentApplied, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if edit.Pin != nil {
		s.lastBaseSHA = edit.Pin.BaseSHA256
	}
	for _, doc := range s.docs {
		if doc.ID != edit.DocumentID {
			continue
		}
		s.applied++
		doc.Revision++
		if s.mergedText != "" {
			doc.Text = s.mergedText
			s.mergedText = ""
		} else {
			doc.Text = edit.Content
		}
		if s.saved {
			doc.BaseSHA256 = pythondocuments.SHA256Hex([]byte(doc.Text))
		}
		return tools.EditorDocumentApplied{
			Document:          *doc,
			Saved:             s.saved,
			CommittedRevision: doc.Revision,
			CommittedSHA256:   doc.BaseSHA256,
		}, nil
	}
	return tools.EditorDocumentApplied{}, errors.New("not found")
}

// TestEditorBridgeMergedEditReportsSavedBaseSHA256 verifies that after a merged
// edit, PublishDraft reports the saved document's BaseSHA256 (not the hash of
// Python's unmerged bytes), clears DiskSHA256 when unsaved, and carries the
// merged saved hash into a subsequent write by the same program.
func TestEditorBridgeMergedEditReportsSavedBaseSHA256(t *testing.T) {
	dir := t.TempDir()
	initial := "line1\nline2\n"
	merged := "python-line1\nperson-line2\n"
	mergedSHA := pythondocuments.SHA256Hex([]byte(merged))
	pythonBytes := []byte("python-line1\nline2\n")

	docs := &mergingEditorDocsStub{
		pythonEditorDocsStub: pythonEditorDocsStub{
			docs: map[string]*tools.EditorDocumentText{
				"r1/a.txt": {
					ID:         "doc-merge",
					RootID:     "r1",
					Path:       "a.txt",
					Revision:   1,
					Text:       initial,
					BaseSHA256: pythondocuments.SHA256Hex([]byte(initial)),
				},
			},
		},
		saved:      true,
		mergedText: merged,
	}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: "sess-1", UserTurn: 1, ToolCallID: "call-1"},
		Source: tools.InvocationSource{
			SourceWorkspaceKind: api.SourceWorkspaceKindProject,
			ProjectSourceBranch: sourcebranch.Trunk,
			ActiveRootID:        "r1",
			Roots:               []projectroot.RootRef{{ID: "r1", Label: "workspace", Path: dir}},
			EditorDocuments:     docs,
		},
		Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}
	bridge := newEditorDocumentsBridge(t.Context(), tc, []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}})

	base1, ok := pythondocuments.DocumentRevision{
		RootID:     "r1",
		DocumentID: "doc-merge",
		Version:    1,
		DiskSHA256: pythondocuments.SHA256Hex([]byte(initial)),
	}.Document()
	if !ok {
		t.Fatal("base1 is not a document version")
	}
	rev1, handled, err := bridge.PublishDraft(t.Context(), "op-merge-1", "r1", "", "a.txt", base1, pythonBytes, func() {})
	testutil.FailErr(t, "first merged PublishDraft", err)
	if !handled {
		t.Fatal("expected handled=true")
	}
	if rev1.DiskSHA256 != mergedSHA {
		t.Fatalf("rev1.DiskSHA256 = %q, want merged saved hash %q (not python bytes %q)", rev1.DiskSHA256, mergedSHA, pythondocuments.SHA256Hex(pythonBytes))
	}

	// Second write by the same program pinned to rev1 carries the merged saved hash.
	base2, ok := rev1.Document()
	if !ok {
		t.Fatal("rev1 is not a document version")
	}
	rev2, handled, err := bridge.PublishDraft(t.Context(), "op-merge-2", "r1", "", "a.txt", base2, []byte("second-write\n"), func() {})
	testutil.FailErr(t, "second PublishDraft", err)
	if !handled || docs.lastBaseSHA != mergedSHA {
		t.Fatalf("second PublishDraft handled=%v lastBaseSHA=%q, want mergedSHA=%q", handled, docs.lastBaseSHA, mergedSHA)
	}
	if rev2.DiskSHA256 != pythondocuments.SHA256Hex([]byte("second-write\n")) {
		t.Fatalf("rev2.DiskSHA256 = %q, want hash of second-write", rev2.DiskSHA256)
	}

	// Unsaved draft must NOT report a DiskSHA256.
	docs.saved = false
	base3, ok := rev2.Document()
	if !ok {
		t.Fatal("rev2 is not a document version")
	}
	rev3, handled, err := bridge.PublishDraft(t.Context(), "op-unsaved", "r1", "", "a.txt", base3, []byte("unsaved\n"), func() {})
	var unsaved *pythondocuments.UnsavedEditError
	if !errors.As(err, &unsaved) {
		t.Fatalf("unsaved PublishDraft err = %v, want UnsavedEditError", err)
	}
	if !handled || !rev3.UnsavedDraft || rev3.DiskSHA256 != "" {
		t.Fatalf("unsaved rev3 = %+v, want UnsavedDraft=true and empty DiskSHA256", rev3)
	}
}

// ReviewPythonFilesForTest exposes reviewPythonFiles to package toolhost_test.
func ReviewPythonFilesForTest(ctx context.Context, tc tools.ToolContext, door *native.PythonMutationDoor, bridge pythondocuments.EditorBridge, changes []pythondocuments.StagedFileMutation) error {
	eb, _ := bridge.(*editorDocumentsBridge)
	review, err := reviewPythonFiles(tc, door, eb, newPythonProtectedPaths(tc))(ctx, changes)
	if err != nil {
		return err
	}
	return review.Admit(ctx)
}
