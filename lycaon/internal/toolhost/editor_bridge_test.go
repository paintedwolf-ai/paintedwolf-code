package toolhost

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/editordoc/editordoctest"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

type pythonEditorDocsStub struct {
	mu      sync.Mutex
	docs    map[string]*tools.EditorDocumentText
	pubErr  error
	saved   bool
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
		doc.IsItsFile = s.saved
		s.applied++
		return tools.EditorDocumentApplied{Document: *doc, Saved: s.saved}, nil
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
func (*pythonEditorDocsStub) PreviewAgentEdits(context.Context, string, []tools.EditorDocumentEdit) ([]tools.EditorDocumentPreview, error) {
	return nil, nil
}
func (*pythonEditorDocsStub) VisitUnsavedDocuments(context.Context, string, sourcebranch.ID, string, string, bool, func(tools.EditorDocumentState) error) error {
	return nil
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
		bridge := newEditorDocumentsBridge(tc)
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

		report, err := overlay.Settle(ctx, true)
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
		bridge := newEditorDocumentsBridge(tc)
		_, handled, err := bridge.PublishDraft(ctx, "r1", "", "empty.txt", pythondocuments.DocumentRevision{RootID: "r1", DocumentRevision: "1"}, []byte("filled\n"))
		testutil.FailErr(t, "publish empty.txt", err)
		if !handled {
			t.Fatal("expected empty.txt to be handled by editor bridge")
		}
		_, handled, err = bridge.PublishDraft(ctx, "r1", "", "absent.txt", pythondocuments.DocumentRevision{RootID: "r1", DocumentRevision: "1", Absent: true}, []byte("created\n"))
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
				store := pythondocuments.NewHostDocumentStore(roots, newEditorDocumentsBridge(tc), native.NewPythonMutationDoor(tc, roots))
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

				report, err := overlay.Settle(ctx, true)
				if err == nil {
					t.Fatal("expected settlement error")
				}
				if tcCase.conflict {
					var conflictErr *pythondocuments.RevisionConflictError
					if !errors.As(err, &conflictErr) {
						t.Fatalf("expected typed RevisionConflictError, got %T: %v", err, err)
					}
					if report == nil || len(report.Conflicts) != 1 {
						t.Fatalf("expected 1 settlement conflict, got report=%+v", report)
					}
				}
				if tcCase.pubErr != nil && !errors.Is(err, tcCase.pubErr) {
					t.Fatalf("expected publication error %v, got %v", tcCase.pubErr, err)
				}
				if len(out.FileEdits) != 0 {
					t.Fatalf("recorded edits on failed editor publish: %+v", out.FileEdits)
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
		newEditorDocumentsBridge(req.ToolCtx),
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
	if _, err := overlay.Settle(ctx, true); err != nil {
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

type realEditorRoots struct{ p *project.Project }

func (r realEditorRoots) Get(context.Context, string) (*project.Project, error) { return r.p, nil }

type realEditorDocuments struct {
	service *editordoc.Service
}

func (a realEditorDocuments) OpenDocument(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, path string) (tools.EditorDocumentText, bool, error) {
	d, ok, err := a.service.OpenText(ctx, projectID, branch, rootID, path)
	if err != nil || !ok {
		return tools.EditorDocumentText{}, false, err
	}
	if d.IsItsFile() {
		base := d.BaseSHA256
		if d.Absent {
			base = ""
		}
		return tools.EditorDocumentText{
			ID: d.ID, FileID: d.FileID, RootID: d.RootID, Path: d.Path,
			Revision: d.Revision, Text: d.Draft, SHA256: d.BaseSHA256, BaseSHA256: base,
			Encoding: d.Encoding, EOL: d.EOL, IsItsFile: true, Diverged: d.Diverged, Absent: d.Absent, ReadWhole: true,
		}, true, nil
	}
	file, err := a.DraftFile(ctx, projectID, d.ID, 0)
	return file.Document, err == nil, err
}

func (a realEditorDocuments) DraftFile(ctx context.Context, projectID, documentID string, revision int64) (tools.EditorDraftFile, error) {
	file, err := a.service.DraftFile(ctx, projectID, documentID, revision)
	if err != nil {
		return tools.EditorDraftFile{}, err
	}
	d := file.Document
	base := d.BaseSHA256
	if d.Absent {
		base = ""
	}
	doc := tools.EditorDocumentText{
		ID: d.ID, FileID: d.FileID, RootID: d.RootID, Path: d.Path,
		Revision: d.Revision, Text: d.Draft, SHA256: textfile.SHA256(file.Bytes), BaseSHA256: base,
		Encoding: d.Encoding, EOL: d.EOL, IsItsFile: d.IsItsFile(), Diverged: d.Diverged, Absent: d.Absent, ReadWhole: true,
	}
	return tools.EditorDraftFile{Document: doc, Content: file.Content, Bytes: file.Bytes}, nil
}

func (a realEditorDocuments) ApplyAgentEdit(ctx context.Context, projectID string, edit tools.EditorDocumentEdit) (tools.EditorDocumentApplied, error) {
	var pin *editordoc.ExecutionPin
	if edit.Pin != nil {
		pin = &editordoc.ExecutionPin{Revision: edit.Pin.Revision, DiskSHA256: edit.Pin.BaseSHA256, Absent: edit.Pin.Absent}
	}
	res, err := a.service.ApplyAgentEdit(ctx, editordoc.AgentEdit{
		ProjectID: projectID, DocumentID: edit.DocumentID, ExpectedRevision: edit.ExpectedRevision,
		ReviewedRevision: edit.ReviewedRevision, Content: edit.Content, OperationID: edit.OperationID,
		SessionID: edit.SessionID, Turn: edit.Turn, ToolCallID: edit.ToolCallID, ToolName: edit.ToolName, Pin: pin,
	})
	if err != nil {
		var changed *editordoc.ExecutionConflict
		switch {
		case errors.As(err, &changed):
			return tools.EditorDocumentApplied{}, &tools.EditorFileChanged{
				RootID: changed.RootID, Path: changed.Path,
				BaseSHA256: changed.Pinned.DiskSHA256, BaseAbsent: changed.Pinned.Absent,
				DiskSHA256: changed.Current.DiskSHA256, DiskAbsent: changed.Current.Absent,
			}
		case errors.Is(err, editordoc.ErrRevisionConflict):
			return tools.EditorDocumentApplied{}, tools.ErrEditorDocumentMoved
		default:
			return tools.EditorDocumentApplied{}, err
		}
	}
	sha := res.Document.BaseSHA256
	if !res.Document.IsItsFile() {
		if file, ferr := a.service.DraftFile(ctx, projectID, res.Document.ID, res.Document.Revision); ferr == nil {
			sha = textfile.SHA256(file.Bytes)
		}
	}
	return tools.EditorDocumentApplied{
		Document: tools.EditorDocumentText{
			ID: res.Document.ID, FileID: res.Document.FileID, RootID: res.Document.RootID, Path: res.Document.Path,
			Revision: res.Document.Revision, Text: res.Document.Draft, SHA256: sha, BaseSHA256: res.Document.BaseSHA256,
			Encoding: res.Document.Encoding, EOL: res.Document.EOL, IsItsFile: res.Document.IsItsFile(), Diverged: res.Document.Diverged, Absent: res.Document.Absent, ReadWhole: true,
		},
		Saved: res.Saved, HeldVersionID: res.HeldVersionID, PublicationError: res.PublicationError,
	}, nil
}

func (realEditorDocuments) FreezeAgentReads(string, string) map[string]documentcore.ReadBasis {
	return nil
}
func (realEditorDocuments) RememberAgentRead(string, string, tools.EditorDocumentText) {}
func (realEditorDocuments) RememberAgentReadSpans(string, string, tools.EditorDocumentText, []documentcore.LineSpan) {
}
func (realEditorDocuments) RememberAgentReadBytes(string, string, tools.EditorDocumentText, documentcore.ReadSource, int64, int64) {
}
func (realEditorDocuments) AdvanceAgentRead(string, string, *tools.AgentReadBases, tools.EditorDocumentEdit, tools.EditorDocumentText) {
}
func (realEditorDocuments) AgentReadBase(context.Context, string, string, string, *tools.AgentReadBases) (tools.EditorDocumentText, error) {
	return tools.EditorDocumentText{}, tools.ErrEditorReadRequired
}
func (realEditorDocuments) PreviewAgentEdits(context.Context, string, []tools.EditorDocumentEdit) ([]tools.EditorDocumentPreview, error) {
	return nil, nil
}
func (realEditorDocuments) ApplyAgentEdits(context.Context, string, []tools.EditorDocumentEdit) ([]tools.EditorDocumentApplied, error) {
	return nil, nil
}
func (realEditorDocuments) VisitUnsavedDocuments(context.Context, string, sourcebranch.ID, string, string, bool, func(tools.EditorDocumentState) error) error {
	return nil
}
func (realEditorDocuments) RetainRevision(context.Context, string, string, int64) error { return nil }
func (realEditorDocuments) SaveForAgentOperation(context.Context, string, sourcebranch.ID, string, string, bool, tools.EditorAgentCall) error {
	return nil
}
func (realEditorDocuments) SaveForAgentLaunch(context.Context, string, sourcebranch.ID, tools.EditorAgentCall, func(string, int64) bool) (tools.EditorLaunchSave, error) {
	return tools.EditorLaunchSave{}, nil
}
func (realEditorDocuments) DirtyDocuments(context.Context, string, sourcebranch.ID) ([]tools.EditorDocumentPath, error) {
	return nil, nil
}
func (realEditorDocuments) VisitAgentPublications(context.Context, string, sourcebranch.ID, string, int, string, func(tools.EditorDocumentPublicationCandidate) error) error {
	return nil
}

func newRealEditorOverlayFixture(t *testing.T) (*editordoc.Service, *project.Project, string, string, *pythondocuments.OverlayAdapter, *tools.ToolInvocationOut, pythondocuments.EditorBridge) {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "real-editor-bridge.db")
	dir := t.TempDir()
	projectID, rootID := testdbseed.DefaultProjectID, uuid.NewString()
	testdbseed.InsertProjectRootWithID(t, sqlDB, projectID, rootID, dir)
	p := &project.Project{ID: projectID, Roots: []project.Root{{ID: rootID, ProjectID: projectID, Path: dir, IsPrimary: true}}}
	ledger := sourceledger.New(sqlDB, t.TempDir(), sourceledger.Timing{})
	service := editordoc.New(editordoctest.NewStore(sqlDB), ledger, ledger.History, realEditorRoots{p: p}, documentcore.New)

	out := &tools.ToolInvocationOut{}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: projectID, SessionID: "sess-real-editor", UserTurn: 1, ToolCallID: "call-real-editor"},
		Source: tools.InvocationSource{
			SourceWorkspaceKind: api.SourceWorkspaceKindProject,
			ActiveRootID:        rootID,
			Roots:               []projectroot.RootRef{{ID: rootID, Label: "workspace", Path: dir}},
			EditorDocuments:     realEditorDocuments{service: service},
		},
		Effects: tools.InvocationEffects{Out: out},
	}
	roots := []pythondocuments.HostRootConfig{{ID: rootID, Dir: dir}}
	bridge := newEditorDocumentsBridge(tc)
	store := pythondocuments.NewHostDocumentStore(roots, bridge, native.NewPythonMutationDoor(tc, roots))
	overlay := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
		ExecutionID: "exec-real-editor",
		Store:       store,
		Roots:       []pythondocuments.RootSpec{{ID: rootID, Label: "workspace", Default: true}},
	})
	return service, p, rootID, dir, overlay, out, bridge
}

func TestEditorBridgeRealServiceAbsentCreateConflictsWhenUserCreatesFile(t *testing.T) {
	ctx := t.Context()

	t.Run("user creates file on disk before settlement", func(t *testing.T) {
		service, p, rootID, dir, overlay, out, _ := newRealEditorOverlayFixture(t)
		openAndWriteOverlay(t, ctx, overlay, "notes.txt", []byte("python-version\n"))

		testutil.FailErr(t, "user creates notes.txt", os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("user-version\n"), 0o644))

		report, err := overlay.Settle(ctx, true)
		var conflictErr *pythondocuments.RevisionConflictError
		if !errors.As(err, &conflictErr) {
			t.Fatalf("expected RevisionConflictError when user creates file before settlement, got %T: %v", err, err)
		}
		if report == nil || len(report.Conflicts) != 1 || len(report.Published) != 0 || len(out.FileEdits) != 0 {
			t.Fatalf("unexpected settlement state: report=%+v edits=%+v", report, out.FileEdits)
		}
		disk, readErr := os.ReadFile(filepath.Join(dir, "notes.txt"))
		testutil.FailErr(t, "read disk notes.txt", readErr)
		if string(disk) != "user-version\n" {
			t.Fatalf("disk text overwritten: got %q, want %q", string(disk), "user-version\n")
		}
		doc, ok, openErr := service.OpenText(ctx, p.ID, p.SourceBranch, rootID, "notes.txt")
		testutil.FailErr(t, "open editor notes.txt", openErr)
		if !ok || doc.Draft != "user-version\n" {
			t.Fatalf("editor document overwritten: ok=%v doc=%+v", ok, doc)
		}
	})

	t.Run("user creates file with unsaved draft in editor before settlement", func(t *testing.T) {
		service, p, rootID, dir, overlay, out, _ := newRealEditorOverlayFixture(t)
		openAndWriteOverlay(t, ctx, overlay, "draft.txt", []byte("python-version\n"))

		testutil.FailErr(t, "user creates draft.txt", os.WriteFile(filepath.Join(dir, "draft.txt"), []byte("user-saved\n"), 0o644))
		opened, openErr := service.Open(ctx, p, "draft.txt", rootID, "", "window", nil)
		testutil.FailErr(t, "user opens draft.txt", openErr)
		_, typeErr := service.ReplaceSnapshot(ctx, opened.ID, p.ID, editordoc.SnapshotReplacement{
			DocumentCommand: editordoc.DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: opened.Revision},
			Content:         "user-unsaved-draft\n",
			EOL:             "lf",
		})
		testutil.FailErr(t, "user edits unsaved draft", typeErr)

		report, err := overlay.Settle(ctx, true)
		var conflictErr *pythondocuments.RevisionConflictError
		if !errors.As(err, &conflictErr) {
			t.Fatalf("expected RevisionConflictError when user has unsaved draft, got %T: %v", err, err)
		}
		if report == nil || len(report.Conflicts) != 1 || len(report.Published) != 0 || len(out.FileEdits) != 0 {
			t.Fatalf("unexpected settlement state: report=%+v edits=%+v", report, out.FileEdits)
		}
		disk, readErr := os.ReadFile(filepath.Join(dir, "draft.txt"))
		testutil.FailErr(t, "read disk draft.txt", readErr)
		if string(disk) != "user-saved\n" {
			t.Fatalf("disk text overwritten: got %q, want %q", string(disk), "user-saved\n")
		}
		doc, ok, docErr := service.OpenText(ctx, p.ID, p.SourceBranch, rootID, "draft.txt")
		testutil.FailErr(t, "open editor draft.txt", docErr)
		if !ok || !doc.Dirty || doc.Draft != "user-unsaved-draft\n" {
			t.Fatalf("unsaved editor draft lost: ok=%v doc=%+v", ok, doc)
		}
	})

	t.Run("user creates empty file before settlement", func(t *testing.T) {
		service, p, rootID, dir, overlay, out, _ := newRealEditorOverlayFixture(t)
		openAndWriteOverlay(t, ctx, overlay, "empty.txt", []byte("python-version\n"))

		testutil.FailErr(t, "user creates empty.txt", os.WriteFile(filepath.Join(dir, "empty.txt"), nil, 0o644))

		report, err := overlay.Settle(ctx, true)
		var conflictErr *pythondocuments.RevisionConflictError
		if !errors.As(err, &conflictErr) {
			t.Fatalf("expected RevisionConflictError when user creates empty file, got %T: %v", err, err)
		}
		if report == nil || len(report.Conflicts) != 1 || len(report.Published) != 0 || len(out.FileEdits) != 0 {
			t.Fatalf("unexpected settlement state: report=%+v edits=%+v", report, out.FileEdits)
		}
		disk, readErr := os.ReadFile(filepath.Join(dir, "empty.txt"))
		testutil.FailErr(t, "read disk empty.txt", readErr)
		if len(disk) != 0 {
			t.Fatalf("empty disk file overwritten: got %q", string(disk))
		}
		doc, ok, docErr := service.OpenText(ctx, p.ID, p.SourceBranch, rootID, "empty.txt")
		testutil.FailErr(t, "open editor empty.txt", docErr)
		if !ok || doc.Draft != "" {
			t.Fatalf("empty editor document overwritten: ok=%v doc=%+v", ok, doc)
		}
	})

	t.Run("control still absent at end writes cleanly", func(t *testing.T) {
		_, _, _, dir, overlay, out, _ := newRealEditorOverlayFixture(t)
		openAndWriteOverlay(t, ctx, overlay, "fresh.txt", []byte("python-fresh\n"))

		report, err := overlay.Settle(ctx, true)
		testutil.FailErr(t, "settle absent control", err)
		if report == nil || !report.CleanCompletion || len(report.Published) != 1 {
			t.Fatalf("unexpected settlement report: %+v", report)
		}
		disk, readErr := os.ReadFile(filepath.Join(dir, "fresh.txt"))
		testutil.FailErr(t, "read disk fresh.txt", readErr)
		if string(disk) != "python-fresh\n" {
			t.Fatalf("fresh.txt = %q, want %q", string(disk), "python-fresh\n")
		}
		if len(out.FileEdits) != 1 || out.FileEdits[0].Before != nil || out.FileEdits[0].After != "python-fresh\n" {
			t.Fatalf("unexpected file edits: %+v", out.FileEdits)
		}
	})

	t.Run("base without revision refuses existing document", func(t *testing.T) {
		service, p, rootID, dir, _, out, bridge := newRealEditorOverlayFixture(t)
		testutil.FailErr(t, "seed existing.txt", os.WriteFile(filepath.Join(dir, "existing.txt"), []byte("user-existing\n"), 0o644))

		for _, rev := range []string{"", "disk:deadbeef"} {
			_, handled, err := bridge.PublishDraft(ctx, rootID, "", "existing.txt", pythondocuments.DocumentRevision{
				RootID:           rootID,
				DocumentRevision: rev,
			}, []byte("python-overwrite\n"))
			var conflictErr *pythondocuments.RevisionConflictError
			if !handled || !errors.As(err, &conflictErr) {
				t.Fatalf("rev=%q: expected handled RevisionConflictError, got handled=%v err=%v", rev, handled, err)
			}
		}
		if len(out.FileEdits) != 0 {
			t.Fatalf("unexpected edits recorded: %+v", out.FileEdits)
		}
		doc, ok, docErr := service.OpenText(ctx, p.ID, p.SourceBranch, rootID, "existing.txt")
		testutil.FailErr(t, "open existing.txt", docErr)
		if !ok || doc.Draft != "user-existing\n" {
			t.Fatalf("existing document overwritten: ok=%v doc=%+v", ok, doc)
		}
	})
}
