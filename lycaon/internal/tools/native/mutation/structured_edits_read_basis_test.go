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
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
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

func TestStructuredEditsEnforceConversationalReadBasisAndRebaseWithoutAutosaveOnOverlap(t *testing.T) {
	initial := "L1_alpha\nL2_beta\nL3_gamma\nL4_delta\nL5_epsilon\n"
	h := newHarness(t, map[string]string{
		"doc.txt": initial,
		"main.go": "package main\n\nfunc calc() int {\n\treturn 1 + 2\n}\n",
	})
	svc, _ := wireRealEditorDocs(t, h)

	// 1. Without any prior read, edit / replace-lines / code-rewrite / tee MUST refuse
	// with EDITOR_DOCUMENT_READ_REQUIRED and leave disk untouched.
	requireRejectCode(t, h.run("", "edit", "--path", "doc.txt", "--old-string", "L2_beta", "--new-string", "L2_NEW"), "EDITOR_DOCUMENT_READ_REQUIRED")
	requireRejectCode(t, h.run("", "replace-lines", "--path", "doc.txt", "--start", "2", "--end", "2", "--content", "L2_NEW"), "EDITOR_DOCUMENT_READ_REQUIRED")
	requireRejectCode(t, h.run("", "code-rewrite", "--path", "main.go", "--pattern", "return 1 + 2", "--rewrite", "return 3"), "EDITOR_DOCUMENT_READ_REQUIRED")
	requireRejectCode(t, h.run("rewritten\n", "tee", "doc.txt"), "EDITOR_DOCUMENT_READ_REQUIRED")
	if h.read("doc.txt") != initial {
		t.Fatalf("refused edits mutated doc.txt: %q", h.read("doc.txt"))
	}

	// 2. Partial span read [1..1] does NOT authorize edit/replace-lines/tee — even
	// when the partial span covers the target line (full conversational read required).
	doc, ok, err := svc.OpenText(t.Context(), h.project.ID, sourcebranch.Trunk, h.project.Roots[0].ID, "doc.txt")
	testutil.FailErr(t, "open doc.txt", err)
	if !ok {
		t.Fatal("expected doc.txt")
	}
	svc.RememberAgentReadSpans(h.project.ID, h.tc.Identity.SessionID, doc.ID, doc.Revision, []documentcore.LineSpan{{StartLine: 1, EndLine: 1}})
	requireRejectCode(t, h.run("", "edit", "--path", "doc.txt", "--old-string", "L1_alpha", "--new-string", "L1_NEW"), "EDITOR_DOCUMENT_READ_REQUIRED")
	requireRejectCode(t, h.run("", "replace-lines", "--path", "doc.txt", "--start", "1", "--end", "1", "--content", "L1_NEW"), "EDITOR_DOCUMENT_READ_REQUIRED")
	requireRejectCode(t, h.run("", "edit", "--path", "doc.txt", "--old-string", "L5_epsilon", "--new-string", "L5_NEW"), "EDITOR_DOCUMENT_READ_REQUIRED")
	requireRejectCode(t, h.run("", "replace-lines", "--path", "doc.txt", "--start", "5", "--end", "5", "--content", "L5_NEW"), "EDITOR_DOCUMENT_READ_REQUIRED")
	// Partial read must not leak unseen-content diagnostics (miss, ambiguity, or line bounds).
	requireRejectCode(t, h.run("", "edit", "--path", "doc.txt", "--old-string", "NO_SUCH_TEXT", "--new-string", "X"), "EDITOR_DOCUMENT_READ_REQUIRED")
	requireRejectCode(t, h.run("", "edit", "--path", "doc.txt", "--old-string", "L", "--new-string", "X"), "EDITOR_DOCUMENT_READ_REQUIRED")
	requireRejectCode(t, h.run("", "replace-lines", "--path", "doc.txt", "--start", "99", "--end", "99", "--content", "X"), "EDITOR_DOCUMENT_READ_REQUIRED")
	requireRejectCode(t, h.run("rewritten\n", "tee", "doc.txt"), "EDITOR_DOCUMENT_READ_REQUIRED")
	if got := h.read("doc.txt"); got != initial {
		t.Fatalf("refused partial-read edits mutated disk: got=%q want=%q", got, initial)
	}
	goDoc, goOK, err := svc.OpenText(t.Context(), h.project.ID, sourcebranch.Trunk, h.project.Roots[0].ID, "main.go")
	testutil.FailErr(t, "open main.go", err)
	if !goOK {
		t.Fatal("expected main.go")
	}
	svc.RememberAgentReadSpans(h.project.ID, h.tc.Identity.SessionID, goDoc.ID, goDoc.Revision, []documentcore.LineSpan{{StartLine: 1, EndLine: 1}})
	requireRejectCode(t, h.run("", "code-rewrite", "--path", "main.go", "--pattern", "return 1 + 2", "--rewrite", "return 3"), "EDITOR_DOCUMENT_READ_REQUIRED")
	svc.RememberAgentRead(h.project.ID, h.tc.Identity.SessionID, goDoc.ID, goDoc.Revision)
	if cr := h.run("", "code-rewrite", "--path", "main.go", "--pattern", "return 1 + 2", "--rewrite", "return 3"); cr.err != nil || cr.result.Status != 0 {
		t.Fatalf("full-read code-rewrite failed: err=%v result=%+v", cr.err, cr.result)
	}
	if got := h.read("main.go"); !strings.Contains(got, "return 3") {
		t.Fatalf("full-read code-rewrite disk = %q, want return 3", got)
	}

	// 3. Full read + overlapping person unsaved draft on line 3:
	// edit MUST refuse with EDITOR_DOCUMENT_CHANGING and MUST NOT autosave person's draft to disk!
	svc.RememberAgentRead(h.project.ID, h.tc.Identity.SessionID, doc.ID, doc.Revision)
	personOpID := uuid.NewString()
	personDoc, err := svc.ReplaceSnapshot(t.Context(), doc.ID, h.project.ID, editordoc.SnapshotReplacement{
		DocumentCommand: editordoc.DocumentCommand{ClientID: "window-1", OperationID: personOpID, ExpectedRevision: doc.Revision},
		Content:         "L1_alpha\nL2_beta\nL3_PERSON_CONFLICT\nL4_delta\nL5_epsilon\n",
		EOL:             "lf",
	})
	testutil.FailErr(t, "person overlapping draft", err)
	requireRejectCode(t, h.run("", "edit", "--path", "doc.txt", "--old-string", "L3_gamma", "--new-string", "L3_AGENT_CONFLICT"), "EDITOR_DOCUMENT_CHANGING")
	if got := h.read("doc.txt"); got != initial {
		t.Fatalf("overlapping edit mutated disk (premature autosave): got=%q want=%q", got, initial)
	}
	// Retry without rereading keeps the original read basis (still sees L3_gamma, NOT L3_PERSON_CONFLICT).
	requireRejectCode(t, h.run("", "edit", "--path", "doc.txt", "--old-string", "L3_PERSON_CONFLICT", "--new-string", "L3_RETRY"), "EDIT_OLD_STRING_NOT_FOUND")

	// 4. Non-overlapping edit on line 5 rebases cleanly against person's line 3 draft,
	// preserves both edits on disk, and withdraws the read basis because the merged result
	// contains the person's text!
	r := h.run("", "edit", "--path", "doc.txt", "--old-string", "L5_epsilon", "--new-string", "L5_AGENT")
	if r.err != nil || r.result.Status != 0 {
		t.Fatalf("non-overlapping rebase failed: err=%v result=%+v", r.err, r.result)
	}
	wantCombined := "L1_alpha\nL2_beta\nL3_PERSON_CONFLICT\nL4_delta\nL5_AGENT\n"
	if got := h.read("doc.txt"); got != wantCombined {
		t.Fatalf("rebased disk = %q, want %q", got, wantCombined)
	}
	// Verify both person and agent contributor records in source_text_contributions
	// by operation, revision, origin, and actor identity.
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
		agentRow.toolName != "edit" {
		t.Fatalf("agent contribution = %+v, want rev=%d origin=%s null person_id session=%s turn=%d tool=edit",
			agentRow, personDoc.Revision+1, api.SourceChangeOriginAgent, h.tc.Identity.SessionID, h.tc.Identity.UserTurn)
	}
	// Merged result withdrew the read basis -> follow-up edit AND standalone tee without reread MUST refuse
	// and MUST NOT autosave any unsaved person draft to disk!
	requireRejectCode(t, h.run("", "edit", "--path", "doc.txt", "--old-string", "L4_delta", "--new-string", "L4_AGENT"), "EDITOR_DOCUMENT_READ_REQUIRED")
	requireRejectCode(t, h.run("overwrite-without-read\n", "tee", "doc.txt"), "EDITOR_DOCUMENT_READ_REQUIRED")
	if got := h.read("doc.txt"); got != wantCombined {
		t.Fatalf("refused standalone tee mutated disk: got=%q want=%q", got, wantCombined)
	}
}

// editorMoveRetryAdapter wraps testEditorAdapter to deterministically force an
// ErrEditorDocumentMoved retry on the first ApplyAgentEdit attempt, while
// updating the document and advancing the conversational basis between attempts
// so attempt 2 transforms and lands against the moved text.
type editorMoveRetryAdapter struct {
	testEditorAdapter
	onFirstMove func() error
	attempts    int
	baseTexts   []string
}

func (a *editorMoveRetryAdapter) AgentReadBase(ctx context.Context, projectID, sessionID, documentID string, frozen *tools.AgentReadBases) (tools.EditorDocumentText, error) {
	doc, err := a.testEditorAdapter.AgentReadBase(ctx, projectID, sessionID, documentID, frozen)
	if err == nil {
		a.baseTexts = append(a.baseTexts, doc.Text)
	}
	return doc, err
}

func (a *editorMoveRetryAdapter) ApplyAgentEdit(ctx context.Context, projectID string, edit tools.EditorDocumentEdit) (tools.EditorDocumentApplied, error) {
	a.attempts++
	if a.attempts == 1 && a.onFirstMove != nil {
		if err := a.onFirstMove(); err != nil {
			return tools.EditorDocumentApplied{}, err
		}
		return tools.EditorDocumentApplied{}, tools.ErrEditorDocumentMoved
	}
	return a.testEditorAdapter.ApplyAgentEdit(ctx, projectID, edit)
}

func TestCodeRewriteEditorMoveRetryAlignsPinWithAppliedBasis(t *testing.T) {
	initial := "package main\n\n// header v1\nfunc calc() int {\n\treturn 1 + 2\n}\n"
	moved := "package main\n\n// header v2 moved\nfunc calc() int {\n\treturn 1 + 2\n}\n"
	wantAfter := "package main\n\n// header v2 moved\nfunc calc() int {\n\treturn 3\n}\n"

	h := newHarness(t, map[string]string{
		"main.go": initial,
	})
	svc, _ := wireRealEditorDocs(t, h)
	doc, ok, err := svc.OpenText(t.Context(), h.project.ID, sourcebranch.Trunk, h.project.Roots[0].ID, "main.go")
	testutil.FailErr(t, "open main.go", err)
	if !ok {
		t.Fatal("expected main.go")
	}
	svc.RememberAgentRead(h.project.ID, h.tc.Identity.SessionID, doc.ID, doc.Revision)

	adapter := &editorMoveRetryAdapter{
		testEditorAdapter: testEditorAdapter{service: svc},
	}
	adapter.onFirstMove = func() error {
		updated, repErr := svc.ReplaceSnapshot(t.Context(), doc.ID, h.project.ID, editordoc.SnapshotReplacement{
			DocumentCommand: editordoc.DocumentCommand{ClientID: "window-1", OperationID: uuid.NewString(), ExpectedRevision: doc.Revision},
			Content:         moved,
			EOL:             "lf",
		})
		if repErr != nil {
			return repErr
		}
		// Advance the conversational read basis to the moved revision so attempt 2
		// transforms against `moved` instead of `initial`.
		svc.RememberAgentRead(h.project.ID, h.tc.Identity.SessionID, updated.ID, updated.Revision)
		return nil
	}
	h.tc.Source.EditorDocuments = adapter

	r := h.run("", "code-rewrite", "--path", "main.go", "--pattern", "return 1 + 2", "--rewrite", "return 3")
	if r.err != nil || r.result.Status != 0 {
		t.Fatalf("code-rewrite retry failed: err=%v result=%+v", r.err, r.result)
	}
	if adapter.attempts != 2 {
		t.Fatalf("ApplyAgentEdit attempts = %d, want 2 (1 editor-moved retry)", adapter.attempts)
	}
	if len(adapter.baseTexts) != 2 || adapter.baseTexts[0] != initial || adapter.baseTexts[1] != moved {
		t.Fatalf("loader baseTexts = %q, want [initial, moved]", adapter.baseTexts)
	}

	// Join: pre-effect revision pins MUST record attempt 1 (`initial`) and attempt 2 (`moved`)
	// in order, with the final pin matching the successfully applied transform basis (`moved`)
	// and carrying the file's canonical identity.
	var recorded []toolcontract.ExecutionRevision
	for _, pins := range h.pins.pins {
		recorded = append(recorded, pins...)
	}
	if len(recorded) != 2 {
		t.Fatalf("recorded revision pins = %d, want 2 (attempt 1 pre-effect + attempt 2 pre-effect)", len(recorded))
	}
	wantInitialSHA := textfile.StringSHA256(initial)
	if recorded[0].ContentSHA256 != wantInitialSHA || recorded[0].ContentBytes != int64(len(initial)) {
		t.Fatalf("attempt 1 pin = (sha=%s bytes=%d), want initial (sha=%s bytes=%d)",
			recorded[0].ContentSHA256, recorded[0].ContentBytes, wantInitialSHA, len(initial))
	}
	applied := recorded[len(recorded)-1]
	wantBasisSHA := textfile.StringSHA256(moved)
	if applied.ContentSHA256 != wantBasisSHA || applied.ContentBytes != int64(len(moved)) {
		t.Fatalf("applied attempt pin = (sha=%s bytes=%d), want moved (sha=%s bytes=%d)",
			applied.ContentSHA256, applied.ContentBytes, wantBasisSHA, len(moved))
	}
	if applied.Path != "main.go" || applied.RootID != h.project.Roots[0].ID {
		t.Fatalf("applied pin identity = (root=%q path=%q), want (root=%q path=%q)",
			applied.RootID, applied.Path, h.project.Roots[0].ID, "main.go")
	}

	// Join: accepted document and disk witness MUST match the rewritten moved text.
	if got := h.read("main.go"); got != wantAfter {
		t.Fatalf("disk witness = %q, want %q", got, wantAfter)
	}
	finalDoc, ok, err := svc.OpenText(t.Context(), h.project.ID, sourcebranch.Trunk, h.project.Roots[0].ID, "main.go")
	testutil.FailErr(t, "reopen main.go", err)
	if !ok || finalDoc.Draft != wantAfter {
		t.Fatalf("document witness = %q (ok=%v), want %q", finalDoc.Draft, ok, wantAfter)
	}
}

type failingPinRecorder struct {
	err   error
	calls int
}

func (r *failingPinRecorder) AppendRevisionPin(context.Context, string, toolcontract.ExecutionRevision) error {
	r.calls++
	return r.err
}

func TestCodeRewriteRecorderFailureAbortsBeforeEffect(t *testing.T) {
	initial := "package main\n\nfunc calc() int {\n\treturn 1 + 2\n}\n"
	h := newHarness(t, map[string]string{
		"main.go": initial,
	})
	svc, _ := wireRealEditorDocs(t, h)
	doc, ok, err := svc.OpenText(t.Context(), h.project.ID, sourcebranch.Trunk, h.project.Roots[0].ID, "main.go")
	testutil.FailErr(t, "open main.go", err)
	if !ok {
		t.Fatal("expected main.go")
	}
	svc.RememberAgentRead(h.project.ID, h.tc.Identity.SessionID, doc.ID, doc.Revision)

	recorderErr := errors.New("revision pin store unavailable")
	rec := &failingPinRecorder{err: recorderErr}
	h.owners.Pins = rec

	r := h.run("", "code-rewrite", "--path", "main.go", "--pattern", "return 1 + 2", "--rewrite", "return 3")
	if !errors.Is(r.err, recorderErr) {
		t.Fatalf("err = %v, want %v", r.err, recorderErr)
	}
	if rec.calls != 1 {
		t.Fatalf("AppendRevisionPin calls = %d, want 1", rec.calls)
	}
	// Pre-effect admission invariant: recorder refusal MUST leave both disk and editor document untouched.
	if got := h.read("main.go"); got != initial {
		t.Fatalf("disk mutated despite recorder refusal: got=%q want=%q", got, initial)
	}
	afterDoc, ok, err := svc.OpenText(t.Context(), h.project.ID, sourcebranch.Trunk, h.project.Roots[0].ID, "main.go")
	testutil.FailErr(t, "reopen main.go", err)
	if !ok || afterDoc.Draft != initial || afterDoc.Revision != doc.Revision {
		t.Fatalf("editor document mutated despite recorder refusal: rev=%d (want %d) draft=%q", afterDoc.Revision, doc.Revision, afterDoc.Draft)
	}
}

func TestStructuredEditAndReplaceLinesRecordSourceRevisionPin(t *testing.T) {
	initial := "alpha\nbeta\n"
	wantSHA := textfile.StringSHA256(initial)

	for _, tc := range []struct {
		name string
		argv []string
		want string
	}{
		{
			name: "edit",
			argv: []string{"edit", "--path", "input.txt", "--old-string", "beta", "--new-string", "gamma"},
			want: "alpha\ngamma\n",
		},
		{
			name: "replace-lines",
			argv: []string{"replace-lines", "--path", "input.txt", "--start", "2", "--end", "2", "--content", "gamma"},
			want: "alpha\ngamma\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, map[string]string{"input.txt": initial})
			r := h.run("", tc.argv...)
			if r.err != nil || r.result.Status != 0 {
				t.Fatalf("%s failed: err=%v result=%+v", tc.name, r.err, r.result)
			}
			if got := h.read("input.txt"); got != tc.want {
				t.Fatalf("disk content = %q, want %q", got, tc.want)
			}
			var recorded []toolcontract.ExecutionRevision
			for _, pins := range h.pins.pins {
				recorded = append(recorded, pins...)
			}
			if len(recorded) != 1 {
				t.Fatalf("%s recorded %d revision pins, want 1", tc.name, len(recorded))
			}
			pin := recorded[0]
			if pin.Role != toolcontract.SourceRevision {
				t.Fatalf("%s pin role = %q, want %q", tc.name, pin.Role, toolcontract.SourceRevision)
			}
			if pin.Path != "input.txt" || pin.RootID != h.project.Roots[0].ID {
				t.Fatalf("%s pin identity = (root=%q path=%q), want (root=%q path=%q)",
					tc.name, pin.RootID, pin.Path, h.project.Roots[0].ID, "input.txt")
			}
			if pin.ContentSHA256 != wantSHA || pin.ContentBytes != int64(len(initial)) {
				t.Fatalf("%s pin digest = (sha=%s bytes=%d), want (sha=%s bytes=%d)",
					tc.name, pin.ContentSHA256, pin.ContentBytes, wantSHA, len(initial))
			}
		})
	}
}

func TestStructuredEditsPinAgentReadBasisWhenDocumentMoved(t *testing.T) {
	for _, tc := range []struct {
		name    string
		path    string
		initial string
		moved   string
		argv    []string
		want    string
	}{
		{
			name:    "edit",
			path:    "doc.txt",
			initial: "L1_alpha\nL2_beta\nL3_gamma\nL4_delta\nL5_epsilon\n",
			moved:   "L1_PERSON_MOVED\nL2_beta\nL3_gamma\nL4_delta\nL5_epsilon\n",
			argv:    []string{"edit", "--path", "doc.txt", "--old-string", "L5_epsilon", "--new-string", "L5_AGENT"},
			want:    "L1_PERSON_MOVED\nL2_beta\nL3_gamma\nL4_delta\nL5_AGENT\n",
		},
		{
			name:    "replace-lines",
			path:    "doc.txt",
			initial: "L1_alpha\nL2_beta\nL3_gamma\nL4_delta\nL5_epsilon\n",
			moved:   "L1_PERSON_MOVED\nL2_beta\nL3_gamma\nL4_delta\nL5_epsilon\n",
			argv:    []string{"replace-lines", "--path", "doc.txt", "--start", "5", "--end", "5", "--content", "L5_AGENT"},
			want:    "L1_PERSON_MOVED\nL2_beta\nL3_gamma\nL4_delta\nL5_AGENT\n",
		},
		{
			name:    "code-rewrite",
			path:    "main.go",
			initial: "package main\n\n// header v1\nfunc calc() int {\n\treturn 1 + 2\n}\n",
			moved:   "package main\n\n// header v2 moved\nfunc calc() int {\n\treturn 1 + 2\n}\n",
			argv:    []string{"code-rewrite", "--path", "main.go", "--pattern", "return 1 + 2", "--rewrite", "return 3"},
			want:    "package main\n\n// header v2 moved\nfunc calc() int {\n\treturn 3\n}\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, map[string]string{tc.path: tc.initial})
			svc, _ := wireRealEditorDocs(t, h)
			doc, ok, err := svc.OpenText(t.Context(), h.project.ID, sourcebranch.Trunk, h.project.Roots[0].ID, tc.path)
			testutil.FailErr(t, "open "+tc.path, err)
			if !ok {
				t.Fatalf("expected %s", tc.path)
			}
			svc.RememberAgentRead(h.project.ID, h.tc.Identity.SessionID, doc.ID, doc.Revision)

			updated, err := svc.ReplaceSnapshot(t.Context(), doc.ID, h.project.ID, editordoc.SnapshotReplacement{
				DocumentCommand: editordoc.DocumentCommand{ClientID: "window-1", OperationID: uuid.NewString(), ExpectedRevision: doc.Revision},
				Content:         tc.moved,
				EOL:             "lf",
			})
			testutil.FailErr(t, "move open document", err)
			if updated.Revision == doc.Revision {
				t.Fatalf("expected moved document revision to advance beyond %d", doc.Revision)
			}

			r := h.run("", tc.argv...)
			if r.err != nil || r.result.Status != 0 {
				t.Fatalf("%s failed: err=%v result=%+v", tc.name, r.err, r.result)
			}
			if got := h.read(tc.path); got != tc.want {
				t.Fatalf("disk content = %q, want %q", got, tc.want)
			}
			var recorded []toolcontract.ExecutionRevision
			for _, pins := range h.pins.pins {
				recorded = append(recorded, pins...)
			}
			if len(recorded) != 1 {
				t.Fatalf("%s recorded %d revision pins, want 1", tc.name, len(recorded))
			}
			wantPin := toolcontract.ExecutionRevision{
				Role:             toolcontract.SourceRevision,
				Mode:             toolcontract.AcceptedDocumentRevision,
				Basis:            toolcontract.CapturedRevision,
				RootID:           h.project.Roots[0].ID,
				Path:             tc.path,
				DocumentID:       doc.ID,
				DocumentRevision: doc.Revision,
				DiskSHA256:       doc.BaseSHA256,
				Representation:   toolcontract.LogicalUTF8LF,
				ContentSHA256:    textfile.StringSHA256(tc.initial),
				ContentBytes:     int64(len(tc.initial)),
			}
			if recorded[0] != wantPin {
				t.Fatalf("%s pin = %+v, want %+v", tc.name, recorded[0], wantPin)
			}
		})
	}
}

func TestStructuredEditsSucceedAboveCommandReadCaptureLimitWithinMutationLimit(t *testing.T) {
	pad := strings.Repeat("// padding line for size check\n", 300)
	textInitial := pad + "target_before\n"
	textWant := pad + "target_after\n"
	goInitial := "package main\n\n" + pad + "func calc() int {\n\treturn 1 + 2\n}\n"
	goWant := "package main\n\n" + pad + "func calc() int {\n\treturn 3\n}\n"

	for _, tc := range []struct {
		name    string
		path    string
		initial string
		argv    []string
		want    string
	}{
		{
			name:    "edit",
			path:    "large.txt",
			initial: textInitial,
			argv:    []string{"edit", "--path", "large.txt", "--old-string", "target_before", "--new-string", "target_after"},
			want:    textWant,
		},
		{
			name:    "replace-lines",
			path:    "large.txt",
			initial: textInitial,
			argv:    []string{"replace-lines", "--path", "large.txt", "--start", "301", "--end", "301", "--content", "target_after"},
			want:    textWant,
		},
		{
			name:    "code-rewrite",
			path:    "large.go",
			initial: goInitial,
			argv:    []string{"code-rewrite", "--path", "large.go", "--pattern", "return 1 + 2", "--rewrite", "return 3"},
			want:    goWant,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, map[string]string{tc.path: tc.initial})
			tightMem, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 1024, State: 1024})
			testutil.FailErr(t, "create tight program memory", err)
			h.owners.Revisions.Memory = tightMem

			r := h.run("", tc.argv...)
			if r.err != nil || r.result.Status != 0 {
				t.Fatalf("%s failed: err=%v result=%+v", tc.name, r.err, r.result)
			}
			if got := h.read(tc.path); got != tc.want {
				t.Fatalf("disk content mismatch (len=%d want=%d)", len(got), len(tc.want))
			}
			var recorded []toolcontract.ExecutionRevision
			for _, pins := range h.pins.pins {
				recorded = append(recorded, pins...)
			}
			if len(recorded) != 1 {
				t.Fatalf("%s recorded %d revision pins, want 1", tc.name, len(recorded))
			}
			wantSHA := textfile.StringSHA256(tc.initial)
			wantPin := toolcontract.ExecutionRevision{
				Role:           toolcontract.SourceRevision,
				Mode:           toolcontract.PublishedDiskRevision,
				Basis:          toolcontract.CapturedRevision,
				RootID:         h.project.Roots[0].ID,
				Path:           tc.path,
				DiskSHA256:     textfile.SHA256([]byte(tc.initial)),
				Representation: toolcontract.UTF8SourceBytes,
				ContentSHA256:  wantSHA,
				ContentBytes:   int64(len(tc.initial)),
			}
			if recorded[0] != wantPin {
				t.Fatalf("%s pin = %+v, want %+v", tc.name, recorded[0], wantPin)
			}
		})
	}
}
