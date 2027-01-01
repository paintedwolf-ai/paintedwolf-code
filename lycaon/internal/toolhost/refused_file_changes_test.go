package toolhost_test

import (
	"bytes"
	"context"
	"errors"
	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/editordoc/editordoctest"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/gitcmd"
	"github.com/lycaon/lycaon/internal/tools/native/mutation"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// noChangesNothingReviewCallers maps every production caller of
// (tools.ToolContext).ReviewFileChanges to the producer row in
// TestNoChangesNothingAcrossAllProducers that exercises it. The contract
// invariant review-file-changes-callers-covered-by-refusal-table discovers
// callers by type and fails if a new caller is missing from this map.
var noChangesNothingReviewCallers = map[string]string{
	"internal/toolhost/python_file_review.go:reviewPythonFiles":                   "python_write",
	"internal/tools/file_change_review.go:ToolContext.ReviewSeparateFileChanges":  "native_rm",
	"internal/tools/native/batch_review.go:ReviewBatch":                           "native_rm",
	"internal/tools/native/batch_review.go:ReviewCoupledBatch":                    "native_gzip",
	"internal/tools/native/editor_document.go:ApplyReviewedDocumentEdit":          "document_edit_pinned",
	"internal/tools/native/editor_document.go:landEditedText":                     "document_edit",
	"internal/tools/native/git_restore_review.go:(*gitReview).review":             "git_checkout_paths",
	"internal/tools/native/gitcmd/file_mutation.go:(*fileMutation).reviewContext": "git_rm",
	"internal/tools/native/source_approval.go:reviewAgentMutation":                "native_mv",
	"internal/tools/native/source_approval.go:reviewHeldAgentMutation":            "python_write",
	"internal/worker/overlay_tools.go:RegisterOverlayTools":                       "document_edit",
	"internal/workflow/persist_tools.go:RegisterPersistTool":                      "document_edit",
}

type noChangeFixture struct {
	t         *testing.T
	dir       string
	project   *project.Project
	svc       *editordoc.Service
	boundary  *sandbox.Boundary
	tc        tools.ToolContext
	mutations *mutation.Owners
	gitOwners *gitcmd.Owners
	writeTool *native.WriteTool
}

type fixedRootsRefusal struct{ p *project.Project }

func (f fixedRootsRefusal) Get(_ context.Context, projectID string) (*project.Project, error) {
	if f.p != nil && f.p.ID == projectID {
		return f.p, nil
	}
	return nil, editordoc.ErrNotFound
}

type realEditorAdapterRefusal struct {
	service *editordoc.Service
}

func (a realEditorAdapterRefusal) OpenDocument(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, path string) (tools.EditorDocumentText, bool, error) {
	d, ok, err := a.service.OpenText(ctx, projectID, branch, rootID, path)
	if err != nil || !ok {
		return tools.EditorDocumentText{}, false, err
	}
	sha, err := d.DraftSHA256()
	if err != nil {
		return tools.EditorDocumentText{}, false, err
	}
	return tools.EditorDocumentText{
		ID: d.ID, FileID: d.FileID, RootID: d.RootID, Path: d.Path,
		Revision: d.Revision, Text: d.Draft, SHA256: sha, BaseSHA256: d.BaseSHA256,
		Encoding: d.Encoding, EOL: d.EOL, Dirty: d.Dirty, Diverged: d.Diverged, Absent: d.Absent, ReadWhole: true,
	}, true, nil
}
func (a realEditorAdapterRefusal) FreezeAgentReads(projectID, sessionID string) map[string]documentcore.ReadBasis {
	return a.service.FreezeAgentReads(projectID, sessionID)
}
func (a realEditorAdapterRefusal) RememberAgentRead(projectID, sessionID string, doc tools.EditorDocumentText) {
	a.service.RememberAgentRead(projectID, sessionID, doc.ID, doc.Revision)
}
func (a realEditorAdapterRefusal) RememberAgentReadSpans(projectID, sessionID string, doc tools.EditorDocumentText, spans []documentcore.LineSpan) {
	a.service.RememberAgentReadSpans(projectID, sessionID, doc.ID, doc.Revision, spans)
}
func (a realEditorAdapterRefusal) RememberAgentReadBytes(projectID, sessionID string, doc tools.EditorDocumentText, source documentcore.ReadSource, start, end int64) {
	a.service.RememberAgentReadBytes(projectID, sessionID, doc.ID, doc.Revision, source, start, end)
}
func (a realEditorAdapterRefusal) AdvanceAgentRead(projectID, sessionID string, frozen *tools.AgentReadBases, edit tools.EditorDocumentEdit, doc tools.EditorDocumentText) {
	a.service.RememberAgentRead(projectID, sessionID, doc.ID, doc.Revision)
	frozen.AdvanceBasis(doc.ID, documentcore.ReadBasis{Revision: doc.Revision, Whole: true})
}
func (a realEditorAdapterRefusal) AgentReadBase(ctx context.Context, projectID, sessionID, documentID string, frozen *tools.AgentReadBases) (tools.EditorDocumentText, error) {
	var lookup editordoc.ReadBasisLookup
	if frozen != nil {
		lookup = frozen.Basis
	}
	d, err := a.service.AgentReadBase(ctx, projectID, sessionID, documentID, lookup)
	if errors.Is(err, editordoc.ErrAgentReadRequired) {
		return tools.EditorDocumentText{}, tools.ErrEditorReadRequired
	}
	if err != nil {
		return tools.EditorDocumentText{}, err
	}
	sha, err := d.DraftSHA256()
	if err != nil {
		return tools.EditorDocumentText{}, err
	}
	return tools.EditorDocumentText{
		ID: d.ID, FileID: d.FileID, RootID: d.RootID, Path: d.Path,
		Revision: d.Revision, Text: d.Draft, SHA256: sha, BaseSHA256: d.BaseSHA256,
		Encoding: d.Encoding, EOL: d.EOL, Dirty: d.Dirty, Diverged: d.Diverged, Absent: d.Absent,
		ReadWhole: d.ReadWhole, ReadSpans: append([]documentcore.LineSpan(nil), d.ReadSpans...),
	}, nil
}
func (a realEditorAdapterRefusal) PreviewAgentEdits(ctx context.Context, projectID string, edits []tools.EditorDocumentEdit) ([]tools.EditorDocumentPreview, error) {
	in := make([]editordoc.AgentEdit, len(edits))
	for i, e := range edits {
		in[i] = editordoc.AgentEdit{ProjectID: projectID, DocumentID: e.DocumentID, ExpectedRevision: e.ExpectedRevision, Content: e.Content, Encoding: e.Encoding, EOL: e.EOL, OperationID: e.OperationID}
	}
	previews, err := a.service.PreviewAgentEdits(ctx, in)
	if err != nil {
		if errors.Is(err, editordoc.ErrRevisionConflict) {
			return nil, tools.ErrEditorDocumentMoved
		}
		return nil, err
	}
	out := make([]tools.EditorDocumentPreview, len(previews))
	for i, p := range previews {
		sha, _ := p.Before.DraftSHA256()
		out[i] = tools.EditorDocumentPreview{
			Before:      tools.EditorDocumentText{ID: p.Before.ID, Revision: p.Before.Revision, Text: p.Before.Draft, SHA256: sha},
			After:       p.After,
			AfterSHA256: p.AfterSHA256,
			BeforeBytes: p.BeforeBytes,
			AfterBytes:  p.AfterBytes,
		}
	}
	return out, nil
}
func (a realEditorAdapterRefusal) ApplyAgentEdit(ctx context.Context, projectID string, edit tools.EditorDocumentEdit) (tools.EditorDocumentApplied, error) {
	res, err := a.service.ApplyAgentEdit(ctx, editordoc.AgentEdit{
		ProjectID: projectID, DocumentID: edit.DocumentID, ExpectedRevision: edit.ExpectedRevision, ReviewedRevision: edit.ReviewedRevision,
		Content: edit.Content, Encoding: edit.Encoding, EOL: edit.EOL, OperationID: edit.OperationID, SessionID: edit.SessionID, Turn: edit.Turn,
		ToolCallID: edit.ToolCallID, ToolName: edit.ToolName,
	})
	if err != nil {
		if errors.Is(err, editordoc.ErrRevisionConflict) {
			return tools.EditorDocumentApplied{}, tools.ErrEditorDocumentMoved
		}
		return tools.EditorDocumentApplied{}, err
	}
	sha, _ := res.Document.DraftSHA256()
	return tools.EditorDocumentApplied{
		Saved: res.Saved, HeldVersionID: res.HeldVersionID, PublicationError: res.PublicationError,
		Document: tools.EditorDocumentText{
			ID: res.Document.ID, FileID: res.Document.FileID, RootID: res.Document.RootID, Path: res.Document.Path,
			Revision: res.Document.Revision, Text: res.Document.Draft, SHA256: sha, BaseSHA256: res.Document.BaseSHA256,
			Encoding: res.Document.Encoding, EOL: res.Document.EOL, Dirty: res.Document.Dirty, Diverged: res.Document.Diverged, Absent: res.Document.Absent,
		},
	}, nil
}
func (a realEditorAdapterRefusal) ApplyAgentEdits(context.Context, string, []tools.EditorDocumentEdit) ([]tools.EditorDocumentApplied, error) {
	return nil, nil
}
func (a realEditorAdapterRefusal) DocumentRevisions(ctx context.Context, projectID string) (map[string]int64, error) {
	return a.service.DocumentRevisions(ctx, projectID)
}
func (a realEditorAdapterRefusal) FirstTextSince(ctx context.Context, projectID, documentID string, since int64, toolCallID string) (int64, bool, error) {
	return a.service.FirstTextSince(ctx, projectID, documentID, since, toolCallID)
}
func (a realEditorAdapterRefusal) VisitUnsavedDocuments(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, path string, recursive bool, fn func(tools.EditorDocumentState) error) error {
	return a.service.VisitUnsavedDocuments(ctx, projectID, branch, rootID, path, recursive, func(d editordoc.DocumentPathState) error {
		return fn(tools.EditorDocumentState{
			ID: d.ID, RootID: d.RootID, Path: d.Path, Revision: d.Revision,
		})
	})
}
func (a realEditorAdapterRefusal) RetainRevision(context.Context, string, string, int64) error {
	return nil
}
func (a realEditorAdapterRefusal) SaveForAgentOperation(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, path string, recursive bool, call tools.EditorAgentCall) error {
	return a.service.SaveForAgentOperation(ctx, projectID, branch, rootID, path, recursive, editordoc.AgentCall{
		SessionID: call.SessionID, Turn: call.Turn, ToolCallID: call.ToolCallID, ToolName: call.ToolName,
	})
}
func (a realEditorAdapterRefusal) SaveForAgentLaunch(ctx context.Context, projectID string, branch sourcebranch.ID, call tools.EditorAgentCall, include func(string, int64) bool) (tools.EditorLaunchSave, error) {
	saved, err := a.service.SaveForAgentLaunch(ctx, projectID, branch, editordoc.AgentCall{
		SessionID: call.SessionID, Turn: call.Turn, ToolCallID: call.ToolCallID, ToolName: call.ToolName,
	}, include)
	launch := tools.EditorLaunchSave{}
	for _, document := range saved.Unsaved {
		launch.Unsaved = append(launch.Unsaved, tools.EditorUnsavedDocument{RootID: document.RootID, Path: document.Path, Cause: string(document.Cause)})
	}
	return launch, err
}
func (a realEditorAdapterRefusal) DirtyDocuments(context.Context, string, sourcebranch.ID) ([]tools.EditorDocumentPath, error) {
	return nil, nil
}
func (a realEditorAdapterRefusal) VisitAgentPublications(context.Context, string, sourcebranch.ID, string, int, string, func(tools.EditorDocumentPublicationCandidate) error) error {
	return nil
}

type noopPinRecorderRefusal struct{}

func (noopPinRecorderRefusal) AppendRevisionPin(context.Context, string, toolcontract.ExecutionRevision) error {
	return nil
}

func runGitRefusal(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return string(out)
}

func newNoChangeFixture(t *testing.T) *noChangeFixture {
	t.Helper()
	dir := t.TempDir()
	runGitRefusal(t, dir, "init", "-q")
	testutil.FailErr(t, "write v1 protected.txt", os.WriteFile(filepath.Join(dir, "protected.txt"), []byte("commit-v1\n"), 0o600))
	testutil.FailErr(t, "write src.txt", os.WriteFile(filepath.Join(dir, "src.txt"), []byte("source-bytes\n"), 0o600))
	runGitRefusal(t, dir, "add", "protected.txt", "src.txt")
	runGitRefusal(t, dir, "commit", "-q", "-m", "v1")

	testutil.FailErr(t, "write v2 protected.txt", os.WriteFile(filepath.Join(dir, "protected.txt"), []byte("commit-v2\n"), 0o600))
	runGitRefusal(t, dir, "add", "protected.txt")
	runGitRefusal(t, dir, "commit", "-q", "-m", "v2")

	database := testdbfixture.Open(t, "refusal-state.db")
	testdbseed.InsertProject(t, database, "proj-refusal")
	_, err := database.ExecContext(t.Context(), `INSERT INTO project_roots (id, project_id, path, label, is_primary, added_at) VALUES ('r1', 'proj-refusal', ?, 'workspace', 1, ?)`, dir, timelayout.Format(time.Now().UTC()))
	testutil.FailErr(t, "insert project root", err)

	rootRef := projectroot.RootRef{ID: "r1", Label: "workspace", Path: dir}
	proj := &project.Project{ID: "proj-refusal", Roots: []project.Root{{ID: "r1", Label: "workspace", Path: dir}}}
	ledger := sourceledger.New(database, t.TempDir(), sourceledger.Timing{})
	store := editordoctest.NewStore(database)
	svc := editordoc.New(store, ledger, ledger.History, fixedRootsRefusal{p: proj}, documentcore.New)
	t.Cleanup(func() { _ = svc.Close(context.Background()) })

	classes, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly, toolcontract.CommandMutation)
	testutil.FailErr(t, "command effects", err)
	allowed := map[string]bool{
		"read": true, "write": true, "delete": true, "chmod": true, "stat": true, "list_dir": true,
		"git_checkout": true, "git_reset": true, "git_rm": true, "git_mv": true, "git_restore": true,
	}
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{{ID: toolprofiles.DefaultToolProfileID, Tools: allowed, CommandEffects: classes}})
	writeTool := &native.WriteTool{Boundary: boundary}
	mutations, err := mutation.NewOwners(native.ExecutionRevisions{Boundary: boundary}, noopPinRecorderRefusal{}, mutation.Operations{
		Write: writeTool, Delete: &native.DeleteTool{Boundary: boundary},
		Move: &native.MoveTool{Boundary: boundary}, Copy: &native.CopyTool{Boundary: boundary},
		Mkdir: &native.MkdirTool{Boundary: boundary}, Chmod: &native.ChmodTool{Boundary: boundary},
		Chown: &native.ChownTool{Boundary: boundary}, Times: &native.TimesTool{Boundary: boundary},
		Extract: &native.ExtractArchiveTool{Boundary: boundary},
	})
	testutil.FailErr(t, "mutation owners", err)
	gitOwners, err := gitcmd.NewOwners(git.NewManager())
	testutil.FailErr(t, "git owners", err)
	gitOwners.Launch = func(context.Context, tools.ToolContext, string, string, []confine.HostService) (lycexec.LaunchPlan, func(context.Context, tools.AgentLaunchOutcome), error) {
		return lycexec.HostLaunch("git"), func(context.Context, tools.AgentLaunchOutcome) {}, nil
	}

	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: proj.ID, SessionID: "sess-refusal", UserTurn: 1, ToolCallID: "call-refusal"},
		Source: tools.InvocationSource{
			SourceWorkspaceKind: api.SourceWorkspaceKindProject,
			ActiveRootID:        rootRef.ID,
			Roots:               []projectroot.RootRef{rootRef},
			EditorDocuments:     realEditorAdapterRefusal{service: svc},
		},
		Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}
	return &noChangeFixture{
		t: t, dir: dir, project: proj, svc: svc, boundary: boundary,
		tc: tc, mutations: mutations, gitOwners: gitOwners, writeTool: writeTool,
	}
}

func (f *noChangeFixture) openUnsaved(rel, draftText string) *editordoc.Document {
	f.t.Helper()
	ctx := f.t.Context()
	doc, err := f.svc.Open(ctx, f.project, rel, "r1", "", "window-1", nil)
	testutil.FailErr(f.t, "open "+rel, err)
	updated, err := f.svc.ReplaceSnapshot(ctx, doc.ID, f.project.ID, editordoc.SnapshotReplacement{
		DocumentCommand: editordoc.DocumentCommand{
			ClientID:         "window-1",
			OperationID:      uuid.NewString(),
			ExpectedRevision: doc.Revision,
		},
		Content: draftText,
		EOL:     "lf",
	})
	testutil.FailErr(f.t, "replace snapshot "+rel, err)
	f.svc.RememberAgentRead(f.project.ID, f.tc.Identity.SessionID, updated.ID, updated.Revision)
	return updated
}

func (f *noChangeFixture) opRequest(opID string, argv ...string) commandprogram.OperationRequest {
	inv := toolcontract.OperationInvocation{
		Kind:          toolcontract.ProgramChildInvocation,
		Identity:      toolcontract.ExecutionIdentity{ProgramID: "program", NodeID: "n1", ExecutionID: uuid.NewString()},
		ActorID:       "actor",
		SessionID:     f.tc.Identity.SessionID,
		Scope:         toolcontract.OperationScope{Kind: toolcontract.ProjectOperationScope, ProjectID: f.project.ID, RootID: "r1"},
		SourceUnitID:  "program",
		Span:          toolcontract.SourceSpan{Line: 1, Column: 1},
		CatalogDigest: toolcontract.LanguageCatalogDigest(),
	}
	fields := make(commandprogram.Fields, len(argv))
	for i, word := range argv {
		fields[i] = commandprogram.Field{Value: word, Span: inv.Span}
	}
	statement := commandsurface.Statement{SyntaxLocation: commandsurface.SyntaxLocation{ID: commandsurface.NodeID(inv.Identity.NodeID), Span: inv.Span}}
	return commandprogram.OperationRequest{Invocation: inv, OperationID: opID, Statement: statement, Argv: fields}
}

func (f *noChangeFixture) runMutationCmd(argv ...string) error {
	f.t.Helper()
	frame, err := projectpaths.NewProgramPaths(f.t.Context(), f.boundary, f.tc, "")
	testutil.FailErr(f.t, "program paths", err)
	prepared, err := f.mutations.Prepare(mutation.Program{Paths: frame}, f.opRequest(argv[0], argv...))
	if err != nil {
		return err
	}
	var stdout, stderr bytes.Buffer
	_, err = prepared.InvokeOwner(f.t.Context(), f.tc, commandprogram.Streams{Input: io.NopCloser(strings.NewReader("")), Output: &stdout, Error: &stderr})
	return err
}

func (f *noChangeFixture) runGitCmd(argv ...string) error {
	f.t.Helper()
	frame, err := projectpaths.NewProgramPaths(f.t.Context(), f.boundary, f.tc, "")
	testutil.FailErr(f.t, "program paths", err)
	prepared, err := f.gitOwners.PrepareGit(frame, f.mutations, f.opRequest("git", argv...))
	if err != nil {
		return err
	}
	var stdout, stderr bytes.Buffer
	res, err := prepared.InvokeOwner(f.t.Context(), f.tc, commandprogram.Streams{Input: io.NopCloser(strings.NewReader("")), Output: &stdout, Error: &stderr})
	if err != nil {
		return err
	}
	if res.Status != 0 {
		return errors.New(strings.TrimSpace(stderr.String()))
	}
	return nil
}

type refusalProducer struct {
	name      string
	extraPath string
	run       func(f *noChangeFixture, openDoc *editordoc.Document) error
}

func refusalProducers() []refusalProducer {
	return []refusalProducer{
		{
			name: "python_write",
			run: func(f *noChangeFixture, openDoc *editordoc.Document) error {
				roots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: f.dir}}
				bridge := toolhost.NewEditorDocumentsBridge(f.t.Context(), f.tc, roots)
				door := native.NewPythonMutationDoor(f.tc, roots)
				store := pythondocuments.NewHostDocumentStore(roots, bridge, door)
				base := pythondocuments.DocumentRevision{RootID: "r1", DiskSHA256: pythondocuments.SHA256Hex([]byte("commit-v2\n"))}
				if openDoc != nil {
					capDraft, _, err := bridge.CaptureDraft(f.t.Context(), "r1", "", "protected.txt")
					testutil.FailErr(f.t, "capture draft", err)
					base = pythondocuments.DocumentRevision{
						RootID:     "r1",
						DocumentID: capDraft.DocumentID,
						Version:    capDraft.Revision,
						DiskSHA256: capDraft.BaseSHA256,
						Absent:     capDraft.Absent,
					}
				}
				target := pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "protected.txt"}
				if err := toolhost.ReviewPythonFilesForTest(f.t.Context(), f.tc, door, bridge, []pythondocuments.StagedFileMutation{{
					Operation:    pythonruntime.WorkspaceWrite,
					Target:       target,
					BaseRevision: base,
					Data:         []byte("python-overwrite\n"),
				}}); err != nil {
					return err
				}
				_, err := store.PublishWrite(f.t.Context(), pythondocuments.PublishWriteRequest{
					Target:       target,
					BaseRevision: base,
					Bytes:        []byte("python-overwrite\n"),
				})
				return err
			},
		},
		{
			name: "python_move",
			run: func(f *noChangeFixture, openDoc *editordoc.Document) error {
				roots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: f.dir}}
				bridge := toolhost.NewEditorDocumentsBridge(f.t.Context(), f.tc, roots)
				door := native.NewPythonMutationDoor(f.tc, roots)
				store := pythondocuments.NewHostDocumentStore(roots, bridge, door)
				srcSHA := pythondocuments.SHA256Hex([]byte("source-bytes\n"))
				srcBase := pythondocuments.DocumentRevision{RootID: "r1", DiskSHA256: srcSHA}
				dstSHA := pythondocuments.SHA256Hex([]byte("commit-v2\n"))
				dstBase := pythondocuments.DocumentRevision{RootID: "r1", DiskSHA256: dstSHA}
				if openDoc != nil {
					capDraft, _, err := bridge.CaptureDraft(f.t.Context(), "r1", "", "protected.txt")
					testutil.FailErr(f.t, "capture draft", err)
					dstBase = pythondocuments.DocumentRevision{
						RootID:     "r1",
						DocumentID: capDraft.DocumentID,
						Version:    capDraft.Revision,
						DiskSHA256: capDraft.BaseSHA256,
						Absent:     capDraft.Absent,
					}
				}
				srcTarget := pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "src.txt"}
				dstTarget := pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "protected.txt"}
				if err := toolhost.ReviewPythonFilesForTest(f.t.Context(), f.tc, door, bridge, []pythondocuments.StagedFileMutation{{
					Operation:          pythonruntime.WorkspaceMove,
					Source:             &srcTarget,
					SourceBaseRevision: &srcBase,
					Target:             dstTarget,
					BaseRevision:       dstBase,
				}}); err != nil {
					return err
				}
				_, err := store.PublishMove(f.t.Context(), pythondocuments.PublishMoveRequest{
					Source:             srcTarget,
					SourceBaseRevision: srcBase,
					Target:             dstTarget,
					TargetBaseRevision: dstBase,
				})
				return err
			},
		},
		{
			name: "native_rm",
			run: func(f *noChangeFixture, _ *editordoc.Document) error {
				return f.runMutationCmd("rm", "protected.txt")
			},
		},
		{
			name:      "native_mv",
			extraPath: "moved.txt",
			run: func(f *noChangeFixture, _ *editordoc.Document) error {
				return f.runMutationCmd("mv", "protected.txt", "moved.txt")
			},
		},
		{
			name:      "native_gzip",
			extraPath: "protected.txt.gz",
			run: func(f *noChangeFixture, _ *editordoc.Document) error {
				return f.runMutationCmd("gzip", "protected.txt")
			},
		},
		{
			name: "document_edit",
			run: func(f *noChangeFixture, _ *editordoc.Document) error {
				_, err := f.writeTool.Apply(f.t.Context(), native.WriteInput{
					Path:    "protected.txt",
					Content: "edited-by-write-tool\n",
				}, f.tc)
				return err
			},
		},
		{
			name: "document_edit_pinned",
			run: func(f *noChangeFixture, _ *editordoc.Document) error {
				revs := native.ExecutionRevisions{Boundary: f.boundary}
				dstPin, err := revs.CaptureDestination(f.t.Context(), f.tc, "protected.txt")
				testutil.FailErr(f.t, "capture pinned dest", err)
				_, err = f.writeTool.Apply(f.t.Context(), native.WriteInput{
					Path:        "protected.txt",
					Content:     "edited-by-pinned-write\n",
					Admission:   native.WriteExecutionPinned,
					Destination: dstPin,
				}, f.tc)
				return err
			},
		},
		{
			name: "git_checkout_paths",
			run: func(f *noChangeFixture, _ *editordoc.Document) error {
				return f.runGitCmd("git", "checkout", "HEAD~1", "--", "protected.txt")
			},
		},
		{
			name: "git_reset_hard",
			run: func(f *noChangeFixture, _ *editordoc.Document) error {
				return f.runGitCmd("git", "reset", "--hard", "HEAD~1")
			},
		},
		{
			name: "git_rm",
			run: func(f *noChangeFixture, _ *editordoc.Document) error {
				return f.runGitCmd("git", "rm", "-f", "--", "protected.txt")
			},
		},
	}
}

func TestNoChangesNothingAcrossAllProducers(t *testing.T) {
	producers := refusalProducers()

	// Verify every producer referenced in noChangesNothingReviewCallers exists in this table.
	byName := make(map[string]bool, len(producers))
	for _, p := range producers {
		byName[p.name] = true
	}
	for site, producerName := range noChangesNothingReviewCallers {
		if !byName[producerName] {
			t.Fatalf("noChangesNothingReviewCallers[%q] references unknown producer %q", site, producerName)
		}
	}

	outcomes := []string{"rule_denies", "person_declines"}
	states := []bool{false, true} // false = closed, true = open with unsaved text

	for _, prod := range producers {
		for _, openUnsaved := range states {
			stateLabel := "closed"
			if openUnsaved {
				stateLabel = "open_unsaved"
			}
			for _, outcome := range outcomes {
				t.Run(prod.name+"/"+stateLabel+"/"+outcome, func(t *testing.T) {
					f := newNoChangeFixture(t)
					const diskBefore = "commit-v2\n"
					const draftBefore = "commit-v2\nunsaved-person-draft\n"

					var openDoc *editordoc.Document
					var revBefore int64
					if openUnsaved {
						openDoc = f.openUnsaved("protected.txt", draftBefore)
						revBefore = openDoc.Revision
					} else {
						f.tc.Source.EditorDocuments = nil
					}

					indexBefore := runGitRefusal(t, f.dir, "ls-files", "--stage")
					headBefore := runGitRefusal(t, f.dir, "rev-parse", "HEAD")

					errRuleDenied := errors.New("rule denied protected.txt")
					errPersonDeclined := errors.New("person declined protected.txt")
					protectedAbs := filepath.Clean(filepath.Join(f.dir, "protected.txt"))
					reviewAsked := false

					f.tc.Files.FileChangeAsks = func(_ context.Context, change tools.FileChange) (bool, error) {
						touches := filepath.Clean(change.Path) == protectedAbs || filepath.Clean(change.FromPath) == protectedAbs
						if !touches {
							return false, nil
						}
						reviewAsked = true
						if outcome == "rule_denies" {
							return false, errRuleDenied
						}
						return true, nil
					}
					f.tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
						for _, change := range changes {
							if filepath.Clean(change.Path) == protectedAbs || filepath.Clean(change.FromPath) == protectedAbs {
								reviewAsked = true
								if outcome == "rule_denies" {
									return errRuleDenied
								}
								return errPersonDeclined
							}
						}
						return nil
					}

					err := prod.run(f, openDoc)
					if err == nil {
						t.Fatalf("%s (%s/%s) succeeded, want refusal", prod.name, stateLabel, outcome)
					}
					if !reviewAsked {
						t.Fatalf("%s (%s/%s) did not consult review for protected.txt (err=%v)", prod.name, stateLabel, outcome, err)
					}

					// Disk bytes must be byte-for-byte identical.
					gotDisk, readErr := os.ReadFile(filepath.Join(f.dir, "protected.txt"))
					testutil.FailErr(t, "read protected.txt after refusal", readErr)
					if string(gotDisk) != diskBefore {
						t.Fatalf("disk protected.txt changed: got %q, want %q", string(gotDisk), diskBefore)
					}
					gotSrc, srcErr := os.ReadFile(filepath.Join(f.dir, "src.txt"))
					testutil.FailErr(t, "read src.txt after refusal", srcErr)
					if string(gotSrc) != "source-bytes\n" {
						t.Fatalf("disk src.txt changed: got %q", string(gotSrc))
					}
					if prod.extraPath != "" {
						if _, statErr := os.Lstat(filepath.Join(f.dir, prod.extraPath)); !os.IsNotExist(statErr) {
							t.Fatalf("refused %s left extra path %s on disk", prod.name, prod.extraPath)
						}
					}

					// Open draft must be byte-for-byte identical (still dirty, same rev & text).
					if openUnsaved {
						afterDoc, ok, docErr := f.svc.OpenText(t.Context(), f.project.ID, sourcebranch.Trunk, "r1", "protected.txt")
						testutil.FailErr(t, "read draft after refusal", docErr)
						if !ok || !afterDoc.Dirty || afterDoc.Revision != revBefore || afterDoc.Draft != draftBefore {
							t.Fatalf("draft changed after %s: ok=%v dirty=%v rev=%d (want %d) draft=%q (want %q)",
								outcome, ok, afterDoc.Dirty, afterDoc.Revision, revBefore, afterDoc.Draft, draftBefore)
						}
					}

					// Git index and HEAD must be byte-for-byte identical.
					if gotIndex := runGitRefusal(t, f.dir, "ls-files", "--stage"); gotIndex != indexBefore {
						t.Fatalf("git index changed:\ngot:\n%s\nwant:\n%s", gotIndex, indexBefore)
					}
					if gotHead := runGitRefusal(t, f.dir, "rev-parse", "HEAD"); gotHead != headBefore {
						t.Fatalf("git HEAD changed: got %q, want %q", gotHead, headBefore)
					}
				})
			}
		}
	}
}

func TestApprovalCoversExactChangeOnly(t *testing.T) {
	base := tools.FileChange{
		Path:     "/repo/a.txt",
		FromPath: "/repo/from.txt",
		Kind:     hitl.FileRemoval,
		Preview: api.ApprovalFileChange{
			RootID:       "r1",
			Path:         "a.txt",
			Operation:    string(api.SourceChangeOpDelete),
			BeforeSHA256: "sha-before-1",
			AfterSHA256:  "sha-after-1",
			PreviewNote:  "note-1",
		},
	}

	mutations := []struct {
		name  string
		alter func(*tools.FileChange)
	}{
		{"recovery_loss", func(c *tools.FileChange) { c.RecoveryLoss = true }},
		{"path", func(c *tools.FileChange) { c.Path = "/repo/other.txt" }},
		{"from_path", func(c *tools.FileChange) { c.FromPath = "/repo/other-from.txt" }},
		{"kind", func(c *tools.FileChange) { c.Kind = hitl.FileContent }},
		{"target_index", func(c *tools.FileChange) { c.Preview.Target = tools.FileChangeTargetIndex }},
		{"operation", func(c *tools.FileChange) { c.Preview.Operation = string(api.SourceChangeOpWrite) }},
		{"before_sha256", func(c *tools.FileChange) { c.Preview.BeforeSHA256 = "sha-before-2" }},
		{"after_sha256", func(c *tools.FileChange) { c.Preview.AfterSHA256 = "sha-after-2" }},
		{"preview_note", func(c *tools.FileChange) { c.Preview.PreviewNote = "note-2" }},
	}

	for _, tcCase := range mutations {
		t.Run("altered_"+tcCase.name+"_asks_again", func(t *testing.T) {
			approvedCtx := tools.WithApprovedFileChanges(t.Context(), base)
			asked := 0
			tc := tools.ToolContext{
				Files: tools.InvocationFiles{
					FileChangeReview: func(_ context.Context, changes []tools.FileChange) error {
						asked += len(changes)
						return nil
					},
				},
			}
			// Exact same change is covered and does not re-ask.
			testutil.FailErr(t, "exact match", tc.ReviewFileChanges(approvedCtx, base))
			if asked != 0 {
				t.Fatalf("exact match re-asked %d times, want 0", asked)
			}
			// Altering any single field must re-ask.
			altered := base
			tcCase.alter(&altered)
			testutil.FailErr(t, "altered "+tcCase.name, tc.ReviewFileChanges(approvedCtx, altered))
			if asked != 1 {
				t.Fatalf("altering %s did not re-ask (asked=%d)", tcCase.name, asked)
			}
		})
	}

	t.Run("unrecoverable_removal_without_reviewer_fails_closed_even_after_ordinary_approval", func(t *testing.T) {
		approvedCtx := tools.WithApprovedFileChanges(t.Context(), base)
		unrecoverable := base
		unrecoverable.RecoveryLoss = true
		tc := tools.ToolContext{}
		err := tc.ReviewFileChanges(approvedCtx, unrecoverable)
		if err == nil {
			t.Fatal("ordinary approval bypassed unrecoverable removal guard when FileChangeReview is nil")
		}
	})

	t.Run("coupled_batch_display_truncation_still_matches_original_and_rejects_recovery_loss", func(t *testing.T) {
		bigText := strings.Repeat("x", 600*1024)
		step1 := tools.FileChange{
			Path: "/repo/out.txt",
			Kind: hitl.FileContent,
			Preview: api.ApprovalFileChange{
				Operation:    string(api.SourceChangeOpWrite),
				Before:       bigText,
				After:        bigText,
				BeforeSHA256: "b1",
				AfterSHA256:  "a1",
			},
		}
		step2 := tools.FileChange{
			Path: "/repo/src.txt",
			Kind: hitl.FileRemoval,
			Preview: api.ApprovalFileChange{
				Operation:    string(api.SourceChangeOpDelete),
				Before:       bigText,
				BeforeSHA256: "b2",
			},
		}
		reviewCalls := 0
		tc := tools.ToolContext{
			Files: tools.InvocationFiles{
				FileChangeAsks: func(context.Context, tools.FileChange) (bool, error) { return true, nil },
				FileChangeReview: func(_ context.Context, _ []tools.FileChange) error {
					reviewCalls++
					return nil
				},
			},
		}
		approvedCtx, err := native.ReviewCoupledBatch(t.Context(), tc, []tools.FileChange{step1, step2}, func(ptc tools.ToolContext, ch tools.FileChange) error {
			return ptc.ReviewFileChanges(t.Context(), ch)
		})
		testutil.FailErr(t, "coupled batch", err)
		if reviewCalls != 1 {
			t.Fatalf("coupled reviewCalls = %d, want 1", reviewCalls)
		}
		// Original unshortened step2 matches despite display truncation.
		testutil.FailErr(t, "step2 matched", tc.ReviewFileChanges(approvedCtx, step2))
		if reviewCalls != 1 {
			t.Fatalf("unshortened step2 re-asked (reviewCalls=%d)", reviewCalls)
		}
		// Adding RecoveryLoss to step2 must ask again.
		step2Loss := step2
		step2Loss.RecoveryLoss = true
		testutil.FailErr(t, "step2 with recovery loss", tc.ReviewFileChanges(approvedCtx, step2Loss))
		if reviewCalls != 2 {
			t.Fatalf("step2 with RecoveryLoss did not re-ask (reviewCalls=%d, want 2)", reviewCalls)
		}
	})
}

type undecided struct{ hitl.CheckpointManager }

type workflowPaths []string

func (p workflowPaths) ContentReview(context.Context, string) (string, *workflowdef.PhaseContentReview, error) {
	if p == nil {
		return "", nil, nil
	}
	return "Release", &workflowdef.PhaseContentReview{Paths: p}, nil
}

// A project's path pattern covers the same files wherever the project writes it.
func TestReviewPatternsCoverTheSamePathsInEveryRule(t *testing.T) {
	root := t.TempDir()
	linked := filepath.Join(t.TempDir(), "linked")
	testutil.FailErr(t, "link the project folder", os.Symlink(root, linked))
	askers := map[string]func(pattern string) *toolhost.ContentApplyService{
		"review rule": func(pattern string) *toolhost.ContentApplyService {
			review, err := settings.NewReviewStoreAt(filepath.Join(t.TempDir(), "review.yaml"))
			testutil.FailErr(t, "create review rules", err)
			testutil.FailErr(t, "store review rule", review.PutGlobal(settings.ReviewConfig{ReviewPaths: []settings.ContentReviewRule{{Path: pattern}}}))
			return &toolhost.ContentApplyService{Mgr: undecided{}, Review: review}
		},
		"workflow": func(pattern string) *toolhost.ContentApplyService {
			review, err := settings.NewReviewStoreAt(filepath.Join(t.TempDir(), "review.yaml"))
			testutil.FailErr(t, "create review rules", err)
			return &toolhost.ContentApplyService{Mgr: undecided{}, Review: review, Workflow: workflowPaths{pattern}}
		},
	}
	tctx := tools.ToolContext{Source: tools.InvocationSource{
		Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}, ActiveRootID: "root",
	}}
	for _, tc := range []struct {
		pattern, path string
		covers        bool
	}{
		{"**", "src/deep/main.go", true},
		{"*", "src/deep/main.go", true},
		{".", "src/deep/main.go", true},
		{"src", "src/deep/main.go", true},
		{"./src/", "src/deep/main.go", true},
		{"docs/../src", "src/deep/main.go", true},
		{"src", "srcs/main.go", false},
		{"src/**", "src/deep/main.go", true},
		{"src/**", "docs/main.go", false},
		{"src/**/*.go", "src/deep/main.go", true},
		{"src/**/*.go", "src/main.go", true},
		{"src/**/*.go", "src/deep/main.md", false},
		{"src/*.go", "src/deep/main.go", false},
		{"**/*.go", "main.go", true},
		{"*.pem", "certs/server/key.pem", true},
		{"*.pem", "certs/server/key.pem.txt", false},
		{"Makefile", "tools/Makefile", true},
		{"tools/Makefile", "Makefile", false},
		{root, "src/main.go", true},
		{root + "/src/**", "src/deep/main.go", true},
		{root + "/src/**", "docs/main.go", false},
		{linked + "/src/*.go", "src/main.go", true},
		{filepath.Dir(root) + "/elsewhere", "src/main.go", false},
		{"../**", "src/main.go", false},
	} {
		for name, asker := range askers {
			t.Run(name+"/"+tc.pattern+"/"+tc.path, func(t *testing.T) {
				resolved := projectpaths.Resolved{Abs: filepath.Join(root, tc.path), DisplayPath: tc.path}
				need, err := asker(tc.pattern).RequiresReview(t.Context(), "write", resolved, tctx)
				testutil.FailErr(t, "decide review", err)
				if need.Required != tc.covers {
					t.Fatalf("a change to %s asks = %v, want %v", tc.path, need.Required, tc.covers)
				}
			})
		}
	}
}

type failingWorkflowReview struct{ err error }

func (f failingWorkflowReview) ContentReview(context.Context, string) (string, *workflowdef.PhaseContentReview, error) {
	return "", nil, f.err
}

type fixedWorkflowReview struct {
	name   string
	review *workflowdef.PhaseContentReview
}

func (f fixedWorkflowReview) ContentReview(context.Context, string) (string, *workflowdef.PhaseContentReview, error) {
	return f.name, f.review, nil
}

func TestRequiresReviewUsesResolvedSecondFolder(t *testing.T) {
	primary := t.TempDir()
	secondary := t.TempDir()
	rootA := projectroot.RootRef{ID: "r1", Label: "app", Path: primary, IsPrimary: true}
	rootB := projectroot.RootRef{ID: "r2", Label: "types", Path: secondary}
	tctx := tools.ToolContext{Source: tools.InvocationSource{
		Roots: []projectroot.RootRef{rootA, rootB}, ActiveRootID: "r1",
	}}
	review, err := settings.NewReviewStoreAt(filepath.Join(t.TempDir(), "review.yaml"))
	testutil.FailErr(t, "create review store", err)
	svc := &toolhost.ContentApplyService{Mgr: undecided{}, Review: review, Workflow: workflowPaths{"src/**"}}
	resolved := projectpaths.Resolved{
		Root:        rootB,
		ScopeRel:    "src/index.ts",
		Abs:         filepath.Join(secondary, "src", "index.ts"),
		DisplayPath: "@types/src/index.ts",
	}
	need, err := svc.RequiresReview(t.Context(), "write", resolved, tctx)
	testutil.FailErr(t, "RequiresReview second folder", err)
	if !need.Required || need.Workflow != "Release" {
		t.Fatalf("need = %+v, want Required=true Workflow=Release", need)
	}
}

func TestReviewNeedForChangesCoversOperationsAndUnreadableWorkflow(t *testing.T) {
	root := t.TempDir()
	folder := projectroot.RootRef{ID: "r1", Label: "app", Path: root, IsPrimary: true}
	reviewStore, err := settings.NewReviewStoreAt(filepath.Join(t.TempDir(), "review.yaml"))
	testutil.FailErr(t, "create review store", err)
	placeOf := func(rel string) projectroot.FilePlaces {
		return projectroot.FilePlaces{Own: []projectroot.Place{{Root: folder, Rel: rel, Abs: filepath.ToSlash(filepath.Join(root, rel))}}}
	}
	actionFor := func(tool string, rels ...string) hitl.ProposedAction {
		var places []projectroot.FilePlaces
		for _, rel := range rels {
			places = append(places, placeOf(rel))
		}
		return hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{Tool: tool, Places: places},
			Scope:      hitl.ActionScope{ProjectDir: root, Folders: []projectroot.RootRef{folder}, SessionID: "s1"},
		}
	}
	for _, tc := range []struct {
		name     string
		workflow toolhost.WorkflowReviewSource
		tool     string
		rels     []string
		changes  []tools.FileChange
		wantAsk  bool
		wantCode policycode.Code
	}{
		{
			name:     "command removal covered by workflow",
			workflow: fixedWorkflowReview{name: "Release", review: &workflowdef.PhaseContentReview{Paths: []string{"src/**"}}},
			tool:     "command",
			rels:     []string{"src/a.go"},
			changes:  []tools.FileChange{{Path: filepath.Join(root, "src", "a.go"), Preview: api.ApprovalFileChange{Path: "src/a.go", Operation: string(api.SourceChangeOpDelete)}}},
			wantAsk:  true,
		},
		{
			name:     "move covered when source matches",
			workflow: fixedWorkflowReview{name: "Release", review: &workflowdef.PhaseContentReview{Paths: []string{"src/**"}}},
			tool:     "command",
			rels:     []string{"tmp/a.go", "src/a.go"},
			changes:  []tools.FileChange{{Path: filepath.Join(root, "tmp", "a.go"), FromPath: filepath.Join(root, "src", "a.go"), Preview: api.ApprovalFileChange{Path: "tmp/a.go", Operation: string(api.SourceChangeOpRename)}}},
			wantAsk:  true,
		},
		{
			name:     "python write outside paths does not ask",
			workflow: fixedWorkflowReview{name: "Release", review: &workflowdef.PhaseContentReview{Paths: []string{"src/**"}}},
			tool:     "python",
			rels:     []string{"docs/readme.md"},
			changes:  []tools.FileChange{{Path: filepath.Join(root, "docs", "readme.md"), Preview: api.ApprovalFileChange{Path: "docs/readme.md", Operation: string(api.SourceChangeOpWrite)}}},
			wantAsk:  false,
		},
		{
			name:     "git staging change does not ask",
			workflow: fixedWorkflowReview{name: "Release", review: &workflowdef.PhaseContentReview{Paths: []string{"**"}}},
			tool:     "command",
			rels:     []string{"src/a.go"},
			changes:  []tools.FileChange{{Path: filepath.Join(root, "src", "a.go"), Preview: api.ApprovalFileChange{Path: "src/a.go", Target: tools.FileChangeTargetIndex}}},
			wantAsk:  false,
		},
		{
			name:     "tool-filtered workflow skips other tools",
			workflow: fixedWorkflowReview{name: "Release", review: &workflowdef.PhaseContentReview{Tools: []string{"write"}, Paths: []string{"**"}}},
			tool:     "command",
			rels:     []string{"src/a.go"},
			changes:  []tools.FileChange{{Path: filepath.Join(root, "src", "a.go"), Preview: api.ApprovalFileChange{Path: "src/a.go", Operation: string(api.SourceChangeOpDelete)}}},
			wantAsk:  false,
		},
		{
			name:     "unreadable workflow refuses change",
			workflow: failingWorkflowReview{err: errors.New("store unavailable")},
			tool:     "command",
			rels:     []string{"src/a.go"},
			changes:  []tools.FileChange{{Path: filepath.Join(root, "src", "a.go"), Preview: api.ApprovalFileChange{Path: "src/a.go", Operation: string(api.SourceChangeOpDelete)}}},
			wantCode: policycode.WorkflowReviewUnread,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &toolhost.ContentApplyService{Mgr: undecided{}, Review: reviewStore, Workflow: tc.workflow}
			_, ask, err := svc.ReviewNeedForChanges(t.Context(), tc.tool, actionFor(tc.tool, tc.rels...), tc.changes)
			if tc.wantCode != (policycode.Code{}) {
				reject := toolrejection.AsToolReject(err)
				if reject == nil || reject.Code != tc.wantCode {
					t.Fatalf("err = %v, want ToolReject %s", err, tc.wantCode)
				}
				return
			}
			testutil.FailErr(t, "ReviewNeedForChanges", err)
			if ask != tc.wantAsk {
				t.Fatalf("ask = %v, want %v", ask, tc.wantAsk)
			}
		})
	}
}
