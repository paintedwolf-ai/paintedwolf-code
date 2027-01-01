package mutation

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/editordoc/editordoctest"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type fixedProjectRoots struct{ p *project.Project }

func (f fixedProjectRoots) Get(_ context.Context, projectID string) (*project.Project, error) {
	if f.p != nil && f.p.ID == projectID {
		return f.p, nil
	}
	return nil, editordoc.ErrNotFound
}

// testEditorAdapter mirrors app.editorDocumentsAdapter over a real editordoc.Service.
type testEditorAdapter struct {
	service *editordoc.Service
}

func (a testEditorAdapter) OpenDocument(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, path string) (tools.EditorDocumentText, bool, error) {
	d, ok, err := a.service.OpenText(ctx, projectID, branch, rootID, path)
	if err != nil || !ok {
		return tools.EditorDocumentText{}, false, err
	}
	return tools.EditorDocumentText{
		ID: d.ID, FileID: d.FileID, RootID: d.RootID, Path: d.Path,
		Revision: d.Revision, Text: d.Draft, BaseSHA256: d.BaseSHA256,
		Encoding: d.Encoding, EOL: d.EOL, Diverged: d.Diverged, Absent: d.Absent, IsItsFile: d.IsItsFile(), ReadWhole: true,
	}, true, nil
}

func (a testEditorAdapter) FreezeAgentReads(projectID, sessionID string) map[string]documentcore.ReadBasis {
	return a.service.FreezeAgentReads(projectID, sessionID)
}

func (a testEditorAdapter) RememberAgentRead(projectID, sessionID string, doc tools.EditorDocumentText) {
	a.service.RememberAgentRead(projectID, sessionID, doc.ID, doc.Revision)
}

func (a testEditorAdapter) RememberAgentReadSpans(projectID, sessionID string, doc tools.EditorDocumentText, spans []documentcore.LineSpan) {
	a.service.RememberAgentReadSpans(projectID, sessionID, doc.ID, doc.Revision, spans)
}

func (a testEditorAdapter) RememberAgentReadBytes(projectID, sessionID string, doc tools.EditorDocumentText, source documentcore.ReadSource, start, end int64) {
	a.service.RememberAgentReadBytes(projectID, sessionID, doc.ID, doc.Revision, source, start, end)
}

func (a testEditorAdapter) AdvanceAgentRead(projectID, sessionID string, frozen *tools.AgentReadBases, edit tools.EditorDocumentEdit, doc tools.EditorDocumentText) {
	if doc.Text == strings.ReplaceAll(edit.Content, "\r\n", "\n") {
		if !doc.ReadWhole {
			a.service.DropAgentRead(projectID, sessionID, doc.ID)
			a.RememberAgentReadSpans(projectID, sessionID, doc, doc.ReadSpans)
		} else {
			a.service.RememberAgentRead(projectID, sessionID, doc.ID, doc.Revision)
		}
		frozen.AdvanceBasis(doc.ID, documentcore.ReadBasis{Revision: doc.Revision, Whole: doc.ReadWhole, Spans: doc.ReadSpans})
		return
	}
	a.service.DropAgentRead(projectID, sessionID, doc.ID)
	frozen.Forget(doc.ID)
}

func (a testEditorAdapter) AgentReadBase(ctx context.Context, projectID, sessionID, documentID string, frozen *tools.AgentReadBases) (tools.EditorDocumentText, error) {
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
	return tools.EditorDocumentText{
		ID: d.ID, FileID: d.FileID, RootID: d.RootID, Path: d.Path,
		Revision: d.Revision, Text: d.Draft, BaseSHA256: d.BaseSHA256,
		Encoding: d.Encoding, EOL: d.EOL, Diverged: d.Diverged, Absent: d.Absent, IsItsFile: d.IsItsFile(),
		ReadWhole: d.ReadWhole, ReadSpans: append([]documentcore.LineSpan(nil), d.ReadSpans...),
	}, nil
}

func (a testEditorAdapter) PreviewAgentEdits(ctx context.Context, projectID string, edits []tools.EditorDocumentEdit) ([]tools.EditorDocumentPreview, error) {
	in := make([]editordoc.AgentEdit, len(edits))
	for i, e := range edits {
		in[i] = editordoc.AgentEdit{ProjectID: projectID, DocumentID: e.DocumentID, ExpectedRevision: e.ExpectedRevision, Content: e.Content, OperationID: e.OperationID}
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
		out[i] = tools.EditorDocumentPreview{
			Before:      tools.EditorDocumentText{ID: p.Before.ID, Revision: p.Before.Revision, Text: p.Before.Draft, SHA256: p.BeforeSHA256},
			After:       p.After,
			AfterSHA256: p.AfterSHA256,
			BeforeBytes: p.BeforeBytes,
			AfterBytes:  p.AfterBytes,
		}
	}
	return out, nil
}

func (a testEditorAdapter) ApplyAgentEdit(ctx context.Context, projectID string, edit tools.EditorDocumentEdit) (tools.EditorDocumentApplied, error) {
	res, err := a.service.ApplyAgentEdit(ctx, editordoc.AgentEdit{
		ProjectID: projectID, DocumentID: edit.DocumentID, ExpectedRevision: edit.ExpectedRevision, ReviewedRevision: edit.ReviewedRevision,
		Content: edit.Content, OperationID: edit.OperationID, SessionID: edit.SessionID, Turn: edit.Turn,
		ToolCallID: edit.ToolCallID, ToolName: edit.ToolName,
	})
	if err != nil {
		if errors.Is(err, editordoc.ErrRevisionConflict) {
			return tools.EditorDocumentApplied{}, tools.ErrEditorDocumentMoved
		}
		return tools.EditorDocumentApplied{}, err
	}
	return tools.EditorDocumentApplied{
		Saved: res.Saved, HeldVersionID: res.HeldVersionID, PublicationError: res.PublicationError,
		Document: tools.EditorDocumentText{
			ID: res.Document.ID, FileID: res.Document.FileID, RootID: res.Document.RootID, Path: res.Document.Path,
			Revision: res.Document.Revision, Text: res.Document.Draft, BaseSHA256: res.Document.BaseSHA256,
			Encoding: res.Document.Encoding, EOL: res.Document.EOL, Diverged: res.Document.Diverged, Absent: res.Document.Absent, IsItsFile: res.Document.IsItsFile(),
		},
	}, nil
}

func (a testEditorAdapter) VisitUnsavedDocuments(context.Context, string, sourcebranch.ID, string, string, bool, func(tools.EditorDocumentState) error) error {
	return nil
}
func (a testEditorAdapter) DocumentRevisions(context.Context, string) (map[string]int64, error) {
	return nil, nil
}
func (a testEditorAdapter) FirstTextSince(context.Context, string, string, int64, string) (int64, bool, error) {
	return 0, false, nil
}
func (a testEditorAdapter) RetainRevision(context.Context, string, string, int64) error { return nil }
func (a testEditorAdapter) SaveForAgentOperation(context.Context, string, sourcebranch.ID, string, string, bool, tools.EditorAgentCall) error {
	return nil
}
func (a testEditorAdapter) DraftFile(ctx context.Context, projectID, documentID string, revision int64) (tools.EditorDraftFile, error) {
	file, err := a.service.DraftFile(ctx, projectID, documentID, revision)
	if err != nil {
		return tools.EditorDraftFile{}, err
	}
	d := file.Document
	return tools.EditorDraftFile{Document: tools.EditorDocumentText{ID: d.ID, Revision: d.Revision, Text: d.Draft, BaseSHA256: d.BaseSHA256, IsItsFile: d.IsItsFile()}, Content: file.Content, Bytes: file.Bytes}, nil
}
func (a testEditorAdapter) SaveForAgentLaunch(context.Context, string, sourcebranch.ID, tools.EditorAgentCall, func(string, int64) bool) (tools.EditorLaunchSave, error) {
	return tools.EditorLaunchSave{}, nil
}
func (a testEditorAdapter) DirtyDocuments(context.Context, string, sourcebranch.ID) ([]tools.EditorDocumentPath, error) {
	return nil, nil
}
func (a testEditorAdapter) VisitAgentPublications(context.Context, string, sourcebranch.ID, string, int, string, func(tools.EditorDocumentPublicationCandidate) error) error {
	return nil
}

func wireRealEditorDocs(t *testing.T, h *harness) (*editordoc.Service, *sourceledger.Store) {
	t.Helper()
	ledger := sourceledger.New(h.db, t.TempDir(), sourceledger.Timing{})
	store := editordoctest.NewStore(h.db)
	svc := editordoc.New(store, ledger, ledger.History, fixedProjectRoots{p: h.project}, documentcore.New)
	t.Cleanup(func() { _ = svc.Close(context.Background()) })
	h.tc.Source.SourceWorkspaceKind = api.SourceWorkspaceKindProject
	h.tc.Source.EditorDocuments = testEditorAdapter{service: svc}
	h.tc.Identity.SessionID = "chat-structured"
	h.tc.Identity.UserTurn = 1
	return svc, ledger
}

func requireRejectCode(t *testing.T, r run, want string) {
	t.Helper()
	reject := toolrejection.AsToolReject(r.err)
	if reject == nil || reject.Code.String() != want {
		t.Fatalf("got err=%v result=%+v, want rejection code %s", r.err, r.result, want)
	}
}

func TestTeeEnforcesReadBasisAndRebasesWithoutAutosaveOnOverlap(t *testing.T) {
	initial := "L1_alpha\nL2_beta\nL3_gamma\nL4_delta\nL5_epsilon\n"
	h := newHarness(t, map[string]string{
		"doc.txt": initial,
	})
	svc, _ := wireRealEditorDocs(t, h)

	// Without a prior read, the write is refused and the disk stays untouched.
	requireRejectCode(t, h.run("rewritten\n", "tee", "doc.txt"), "EDITOR_DOCUMENT_READ_REQUIRED")
	if h.read("doc.txt") != initial {
		t.Fatalf("refused write mutated doc.txt: %q", h.read("doc.txt"))
	}

	// A partial read does not authorize a whole write.
	doc, ok, err := svc.OpenText(t.Context(), h.project.ID, sourcebranch.Trunk, h.project.Roots[0].ID, "doc.txt")
	testutil.FailErr(t, "open doc.txt", err)
	if !ok {
		t.Fatal("expected doc.txt")
	}
	svc.RememberAgentReadSpans(h.project.ID, h.tc.Identity.SessionID, doc.ID, doc.Revision, []documentcore.LineSpan{{StartLine: 1, EndLine: 1}})
	requireRejectCode(t, h.run("rewritten\n", "tee", "doc.txt"), "EDITOR_DOCUMENT_READ_REQUIRED")
	if got := h.read("doc.txt"); got != initial {
		t.Fatalf("refused partial-read write mutated disk: got=%q want=%q", got, initial)
	}

	// A change that overlaps a person's unsaved draft is refused, and the draft
	// is not saved on the way.
	svc.RememberAgentRead(h.project.ID, h.tc.Identity.SessionID, doc.ID, doc.Revision)
	personOpID := uuid.NewString()
	personDoc, err := svc.ReplaceSnapshot(t.Context(), doc.ID, h.project.ID, editordoc.SnapshotReplacement{
		DocumentCommand: editordoc.DocumentCommand{ClientID: "window-1", OperationID: personOpID, ExpectedRevision: doc.Revision},
		Content:         "L1_alpha\nL2_beta\nL3_PERSON_CONFLICT\nL4_delta\nL5_epsilon\n",
		EOL:             "lf",
	})
	testutil.FailErr(t, "person overlapping draft", err)
	requireRejectCode(t, h.run("L1_alpha\nL2_beta\nL3_AGENT_CONFLICT\nL4_delta\nL5_epsilon\n", "tee", "doc.txt"), "EDITOR_DOCUMENT_CHANGING")
	if got := h.read("doc.txt"); got != initial {
		t.Fatalf("overlapping edit mutated disk (premature autosave): got=%q want=%q", got, initial)
	}
	// A change elsewhere merges with the draft. The merged text holds words the
	// agent has not read, so its read basis is withdrawn.
	r := h.run("L1_alpha\nL2_beta\nL3_gamma\nL4_delta\nL5_AGENT\n", "tee", "doc.txt")
	if r.err != nil || r.result.Status != 0 {
		t.Fatalf("non-overlapping rebase failed: err=%v result=%+v", r.err, r.result)
	}
	wantCombined := "L1_alpha\nL2_beta\nL3_PERSON_CONFLICT\nL4_delta\nL5_AGENT\n"
	if got := h.read("doc.txt"); got != wantCombined {
		t.Fatalf("rebased disk = %q, want %q", got, wantCombined)
	}
	type contribRow struct {
		revision    int64
		operationID string
		origin      string
		personID    sql.NullString
		clientID    string
		sessionID   string
		turn        int
		toolName    string
	}
	var contribs []contribRow
	rows, qerr := h.db.QueryContext(t.Context(), `
		SELECT revision, operation_id, origin, person_id, client_id, session_id, turn, tool_name
		FROM source_text_contributions
		WHERE document_id = ?
		ORDER BY revision ASC`, doc.ID)
	testutil.FailErr(t, "query contributions", qerr)
	defer rows.Close()
	for rows.Next() {
		var row contribRow
		testutil.FailErr(t, "scan contribution", rows.Scan(
			&row.revision, &row.operationID, &row.origin, &row.personID,
			&row.clientID, &row.sessionID, &row.turn, &row.toolName,
		))
		contribs = append(contribs, row)
	}
	testutil.FailErr(t, "iterate contributions", rows.Err())
	if len(contribs) != 2 {
		t.Fatalf("expected 2 contributor rows (person + agent), got %+v", contribs)
	}
	userRow, agentRow := contribs[0], contribs[1]
	if userRow.revision != personDoc.Revision || userRow.operationID != personOpID ||
		userRow.origin != string(api.SourceChangeOriginUser) ||
		!userRow.personID.Valid || userRow.personID.String == "" ||
		userRow.clientID != "window-1" || userRow.sessionID != "" {
		t.Fatalf("person contribution = %+v, want rev=%d op=%s origin=%s non-empty person_id client=window-1 session=''",
			userRow, personDoc.Revision, personOpID, api.SourceChangeOriginUser)
	}
	if agentRow.revision != personDoc.Revision+1 || agentRow.operationID == "" || agentRow.operationID == personOpID ||
		agentRow.origin != string(api.SourceChangeOriginAgent) ||
		agentRow.personID.Valid ||
		agentRow.sessionID != h.tc.Identity.SessionID || agentRow.turn != h.tc.Identity.UserTurn ||
		agentRow.toolName != "write" {
		t.Fatalf("agent contribution = %+v, want rev=%d origin=%s null person_id session=%s turn=%d tool=write",
			agentRow, personDoc.Revision+1, api.SourceChangeOriginAgent, h.tc.Identity.SessionID, h.tc.Identity.UserTurn)
	}
	requireRejectCode(t, h.run("overwrite-without-read\n", "tee", "doc.txt"), "EDITOR_DOCUMENT_READ_REQUIRED")
	if got := h.read("doc.txt"); got != wantCombined {
		t.Fatalf("refused standalone tee mutated disk: got=%q want=%q", got, wantCombined)
	}
}
