//go:build linux || darwin

package database

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/pkg/api"
)

type reconcileRootSource struct{ p *project.Project }

func (r reconcileRootSource) Get(context.Context, string) (*project.Project, error) { return r.p, nil }

type reconcileTestEditorDocs struct {
	*workspaceDrafts
	service              *editordoc.Service
	editorPath           string
	failApplyAfterCommit bool
}

func toEditorDocText(doc *editordoc.Document) (tools.EditorDocumentText, error) {
	sha, err := doc.DraftSHA256()
	if err != nil {
		return tools.EditorDocumentText{}, err
	}
	base := doc.BaseSHA256
	if doc.Absent {
		base = ""
	}
	return tools.EditorDocumentText{
		ID: doc.ID, FileID: doc.FileID, RootID: doc.RootID, Path: doc.Path,
		Revision: doc.Revision, Text: doc.Draft, SHA256: sha, BaseSHA256: base,
		Encoding: doc.Encoding, EOL: doc.EOL, Dirty: doc.Dirty, Diverged: doc.Diverged,
		Absent: doc.Absent, ReadWhole: true,
	}, nil
}

func (d *reconcileTestEditorDocs) OpenDocument(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, path string) (tools.EditorDocumentText, bool, error) {
	if path != d.editorPath {
		return tools.EditorDocumentText{}, false, nil
	}
	doc, ok, err := d.service.OpenText(ctx, projectID, branch, rootID, path)
	if err != nil || !ok {
		return tools.EditorDocumentText{}, false, err
	}
	text, err := toEditorDocText(doc)
	if err != nil {
		return tools.EditorDocumentText{}, false, err
	}
	return text, true, nil
}

func (d *reconcileTestEditorDocs) RetainRevision(ctx context.Context, projectID, documentID string, revision int64) error {
	_, err := d.service.Pin(ctx, projectID, documentID, revision)
	return err
}

func (d *reconcileTestEditorDocs) ReadPinnedDocument(ctx context.Context, projectID, documentID string, revision int64) (tools.EditorDocumentText, error) {
	doc, err := d.service.Pin(ctx, projectID, documentID, revision)
	if err != nil {
		return tools.EditorDocumentText{}, err
	}
	return toEditorDocText(doc)
}

func (d *reconcileTestEditorDocs) ApplyAgentEdit(ctx context.Context, projectID string, edit tools.EditorDocumentEdit) (tools.EditorDocumentApplied, error) {
	var pin *editordoc.ExecutionPin
	if edit.Pin != nil {
		pin = &editordoc.ExecutionPin{Revision: edit.Pin.Revision, DiskSHA256: edit.Pin.BaseSHA256, Absent: edit.Pin.Absent}
	}
	res, err := d.service.ApplyAgentEdit(ctx, editordoc.AgentEdit{
		ProjectID: projectID, DocumentID: edit.DocumentID, ExpectedRevision: edit.ExpectedRevision,
		ReviewedRevision: edit.ReviewedRevision, Content: edit.Content, OperationID: edit.OperationID,
		RetainDraft: edit.RetainDraft, SessionID: edit.SessionID, Turn: edit.Turn,
		ToolCallID: edit.ToolCallID, ToolName: edit.ToolName, Pin: pin,
	})
	if err != nil {
		if errors.Is(err, editordoc.ErrRevisionConflict) {
			return tools.EditorDocumentApplied{}, tools.ErrEditorDocumentMoved
		}
		return tools.EditorDocumentApplied{}, err
	}
	if d.failApplyAfterCommit {
		d.failApplyAfterCommit = false
		return tools.EditorDocumentApplied{}, errors.New("lost editor edit confirmation")
	}
	sha, err := res.Document.DraftSHA256()
	if err != nil {
		return tools.EditorDocumentApplied{}, err
	}
	return tools.EditorDocumentApplied{
		Document: tools.EditorDocumentText{
			ID: res.Document.ID, FileID: res.Document.FileID, RootID: res.Document.RootID,
			Path: res.Document.Path, Revision: res.Document.Revision, Text: res.Document.Draft,
			SHA256: sha, BaseSHA256: res.Document.BaseSHA256, Encoding: res.Document.Encoding,
			EOL: res.Document.EOL, Dirty: res.Document.Dirty, Diverged: res.Document.Diverged,
			Absent: res.Document.Absent, ReadWhole: true,
		},
		Saved: res.Saved, HeldVersionID: res.HeldVersionID, PublicationError: res.PublicationError,
	}, nil
}

func (d *reconcileTestEditorDocs) PreviewAgentEdits(ctx context.Context, projectID string, edits []tools.EditorDocumentEdit) ([]tools.EditorDocumentPreview, error) {
	inputs := make([]editordoc.AgentEdit, len(edits))
	for i, edit := range edits {
		var pin *editordoc.ExecutionPin
		if edit.Pin != nil {
			pin = &editordoc.ExecutionPin{Revision: edit.Pin.Revision, DiskSHA256: edit.Pin.BaseSHA256, Absent: edit.Pin.Absent}
		}
		inputs[i] = editordoc.AgentEdit{
			ProjectID: projectID, DocumentID: edit.DocumentID, ExpectedRevision: edit.ExpectedRevision,
			Content: edit.Content, OperationID: edit.OperationID, RetainDraft: edit.RetainDraft, Pin: pin,
		}
	}
	previews, err := d.service.PreviewAgentEdits(ctx, inputs)
	if err != nil {
		if errors.Is(err, editordoc.ErrRevisionConflict) {
			return nil, tools.ErrEditorDocumentMoved
		}
		return nil, err
	}
	out := make([]tools.EditorDocumentPreview, len(previews))
	for i, preview := range previews {
		before, err := toEditorDocText(preview.Before)
		if err != nil {
			return nil, err
		}
		out[i] = tools.EditorDocumentPreview{
			Before: before, After: preview.After, AfterSHA256: preview.AfterSHA256,
			BeforeBytes: preview.BeforeBytes, AfterBytes: preview.AfterBytes,
		}
	}
	return out, nil
}

func (d *reconcileTestEditorDocs) RememberAgentRead(projectID, sessionID string, doc tools.EditorDocumentText) {
	d.service.RememberAgentRead(projectID, sessionID, doc.ID, doc.Revision)
}

func (d *reconcileTestEditorDocs) ReviewedEditStatus(ctx context.Context, projectID, rootID, docID, opID string) (bool, bool) {
	return d.service.ReviewedEditStatus(ctx, projectID, rootID, docID, opID)
}

type reconcileTestJournal struct {
	*projectsource.SourceMutationService
	failSettle bool
}

func (j *reconcileTestJournal) SettleEffects(ctx context.Context, effects []sourceeffect.PendingEffects) error {
	err := j.SourceMutationService.SettleEffects(ctx, effects)
	if j.failSettle {
		j.failSettle = false
		return errors.New("settlement confirmation lost")
	}
	return err
}

// TestReconcileKeepsCertainResultsAcrossDiskAndEditorOrders exercises real
// Reviews.Decide, PublishDatabaseChanges, projectsource, editordoc, and
// native.ObserveReviewedPublication for both disk-then-editor and
// editor-then-disk two-file proposals.
func TestReconcileKeepsCertainResultsAcrossDiskAndEditorOrders(t *testing.T) {
	for _, tcCase := range []struct {
		name       string
		editorFile string
	}{
		{"disk-then-editor", "source.go"},
		{"editor-then-disk", "caller.go"},
	} {
		t.Run(tcCase.name, func(t *testing.T) {
			w := newReviewWorld(t, map[string]string{
				"caller.go": "package src\nfunc Caller(){ Callee() }\n",
				"source.go": "package src\nfunc Callee(){}\n",
			})
			ctx := sandbox.WithSessionID(t.Context(), w.f.Session)
			proj := &project.Project{
				ID:    testdbseed.DefaultProjectID,
				Roots: []project.Root{{ID: "r1", ProjectID: testdbseed.DefaultProjectID, Path: w.f.Dir, IsPrimary: true}},
			}
			ledger := sourceledger.New(w.f.Database, t.TempDir(), sourceledger.Timing{})
			edService := editordoc.New(editordoc.NewStoreAt(w.f.Database, t.TempDir()), ledger, ledger.History, reconcileRootSource{p: proj}, documentcore.New)
			t.Cleanup(func() { testutil.FailErr(t, "close editordoc", edService.Close(context.Background())) })

			openDoc, err := edService.Open(ctx, proj, tcCase.editorFile, "r1", "", "", nil)
			testutil.FailErr(t, "open editor doc", err)
			edDocs := &reconcileTestEditorDocs{
				workspaceDrafts: newWorkspaceDrafts(),
				service:         edService,
				editorPath:      tcCase.editorFile,
			}
			journal := &reconcileTestJournal{SourceMutationService: w.mutations}

			baseConfigure := w.f.Configure
			w.f.Configure = func(tc *tools.ToolContext) {
				tc.Source.SourceWorkspaceKind = api.SourceWorkspaceKindProject
				tc.Source.EditorDocuments = edDocs
				tc.Source.SourceMutations = journal
				baseConfigure(tc)
			}

			if out := w.run(t, renaming("Callee", "Next")(t, w)); out.Status != 0 {
				t.Fatalf("request %+v refusal=%+v", out, out.Refusal)
			}

			tc := *w.latest
			tc.Source.SourceWorkspaceKind = api.SourceWorkspaceKindProject
			tc.Source.EditorDocuments = edDocs
			tc.Source.SourceMutations = journal
			tc.Identity.UserTurn = 1
			tc.Files.FileChangeReview = func(context.Context, []tools.FileChange) error { return nil }

			stored, err := tc.Host.Databases.Reviews(w.entry.Key, databaseCacheBudget(t), nil)
			testutil.FailErr(t, "stored reviews", err)
			items, err := stored.List(ctx)
			testutil.FailErr(t, "list", err)
			if len(items) != 1 || items[0].State != workspace.ReviewReady {
				t.Fatalf("proposals %+v", items)
			}
			item := items[0]

			reviews, err := toolhost.PersonDatabaseReviews(tc, w.entry, w.revisions)
			testutil.FailErr(t, "person reviews", err)
			publish := w.revisions.PublishDatabaseChanges(tc, w.entry, func(string, []string) (func(), error) { return func() {}, nil })

			if tcCase.name == "disk-then-editor" {
				journal.failSettle = true
			} else {
				edDocs.failApplyAfterCommit = true
			}

			got, err := reviews.Decide(ctx, item.Intent.PlanID, item.Digest, true, func(pctx context.Context, in relation.Intent, p relation.Preview, bases []string, prepared func([]string) error) ([]workspace.FileResult, error) {
				return publish(pctx, in, p, bases, func(ids []string) error {
					if err := prepared(ids); err != nil {
						return err
					}
					if tcCase.name == "disk-then-editor" {
						// Advance the open editor doc revision so file 1 fails pin check
						// (FileNotSaved) while file 0 (disk) commits and hits settlement failure.
						_, err := edService.ReplaceSnapshot(ctx, openDoc.ID, proj.ID, editordoc.SnapshotReplacement{
							DocumentCommand: editordoc.DocumentCommand{
								ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: openDoc.Revision,
							},
							Content: "package src\nfunc Callee(){ return }\n",
							EOL:     "lf",
						})
						return err
					}
					return nil
				})
			})
			testutil.FailErr(t, "decide", err)
			if got.State != workspace.ReviewUnconfirmed || !slices.Equal(got.Results, []workspace.FileResult{workspace.FileUnknown, workspace.FileNotSaved}) {
				t.Fatalf("after decide: state=%q results=%v", got.State, got.Results)
			}
			if len(got.JournalIDs) != 2 {
				t.Fatalf("journal IDs = %v, want 2", got.JournalIDs)
			}
			_, firstIsEditor := native.ParseEditorReviewRef(got.JournalIDs[0])
			_, secondIsEditor := native.ParseEditorReviewRef(got.JournalIDs[1])
			if tcCase.name == "disk-then-editor" && (firstIsEditor || !secondIsEditor) {
				t.Fatalf("disk-then-editor journal IDs = %v", got.JournalIDs)
			}
			if tcCase.name == "editor-then-disk" && (!firstIsEditor || secondIsEditor) {
				t.Fatalf("editor-then-disk journal IDs = %v", got.JournalIDs)
			}

			// Reconcile through real ObserveReviewedPublication (projectsource + editordoc).
			// Only the unknown first file may be queried; the certain FileNotSaved
			// second file must stay FileNotSaved.
			realObserve := native.ObserveReviewedPublication(tc, w.entry)
			var queried []string
			settled, err := reviews.Reconcile(ctx, item.Intent.PlanID, item.Digest, func(octx context.Context, ref string) (bool, bool) {
				queried = append(queried, ref)
				return realObserve(octx, ref)
			})
			testutil.FailErr(t, "reconcile", err)
			if !slices.Equal(queried, []string{got.JournalIDs[0]}) {
				t.Fatalf("reconcile queried %v, want only [%s]", queried, got.JournalIDs[0])
			}
			if settled.State != workspace.ReviewPartial || !slices.Equal(settled.Results, []workspace.FileResult{workspace.FileSaved, workspace.FileNotSaved}) {
				t.Fatalf("after reconcile: state=%q results=%v", settled.State, settled.Results)
			}

			// Also verify directly that an untouched editor file with no receipt
			// reports (false, true) through real ObserveReviewedPublication.
			if tcCase.name == "disk-then-editor" {
				if applied, ok := realObserve(ctx, got.JournalIDs[1]); applied || !ok {
					t.Fatalf("untouched editor ObserveReviewedPublication = (%v, %v), want (false, true)", applied, ok)
				}
			}
		})
	}
}

// TestReconcileEditorSaveSupersededByRenameStaysUnknownAfterReopen verifies
// that when an editor save succeeds, its confirmation is lost, and another
// document is renamed onto that path (cascade-deleting the receipt), Reconcile
// keeps the file FileUnknown both before and after reopening, while an
// operation that never began on a live document still settles as FileNotSaved.
func TestReconcileEditorSaveSupersededByRenameStaysUnknownAfterReopen(t *testing.T) {
	w := newReviewWorld(t, map[string]string{
		"source.go": "package src\nfunc Callee(){}\n",
		"mover.go":  "package src\nfunc Other(){}\n",
	})
	ctx := sandbox.WithSessionID(t.Context(), w.f.Session)
	proj := &project.Project{
		ID:    testdbseed.DefaultProjectID,
		Roots: []project.Root{{ID: "r1", ProjectID: testdbseed.DefaultProjectID, Path: w.f.Dir, IsPrimary: true}},
	}
	edStoreDir := t.TempDir()
	ledgerDir := t.TempDir()
	ledger := sourceledger.New(w.f.Database, ledgerDir, sourceledger.Timing{})
	edService := editordoc.New(editordoc.NewStoreAt(w.f.Database, edStoreDir), ledger, ledger.History, reconcileRootSource{p: proj}, documentcore.New)
	t.Cleanup(func() { testutil.FailErr(t, "close editordoc", edService.Close(context.Background())) })

	targetDoc, err := edService.Open(ctx, proj, "source.go", "r1", "", "", nil)
	testutil.FailErr(t, "open target", err)
	moverDoc, err := edService.Open(ctx, proj, "mover.go", "r1", "", "", nil)
	testutil.FailErr(t, "open mover", err)

	edDocs := &reconcileTestEditorDocs{
		workspaceDrafts:      newWorkspaceDrafts(),
		service:              edService,
		editorPath:           "source.go",
		failApplyAfterCommit: true,
	}
	baseConfigure := w.f.Configure
	w.f.Configure = func(tc *tools.ToolContext) {
		tc.Source.SourceWorkspaceKind = api.SourceWorkspaceKindProject
		tc.Source.EditorDocuments = edDocs
		baseConfigure(tc)
	}

	if out := w.run(t, renaming("Callee", "Next")(t, w)); out.Status != 0 {
		t.Fatalf("request %+v refusal=%+v", out, out.Refusal)
	}
	tc := *w.latest
	tc.Source.SourceWorkspaceKind = api.SourceWorkspaceKindProject
	tc.Source.EditorDocuments = edDocs
	tc.Source.SourceMutations = w.mutations
	tc.Identity.UserTurn = 1
	tc.Files.FileChangeReview = func(context.Context, []tools.FileChange) error { return nil }

	stored, err := tc.Host.Databases.Reviews(w.entry.Key, databaseCacheBudget(t), nil)
	testutil.FailErr(t, "stored reviews", err)
	items, err := stored.List(ctx)
	testutil.FailErr(t, "list", err)
	if len(items) != 1 || items[0].State != workspace.ReviewReady {
		t.Fatalf("proposals %+v", items)
	}
	item := items[0]

	reviews, err := toolhost.PersonDatabaseReviews(tc, w.entry, w.revisions)
	testutil.FailErr(t, "person reviews", err)
	publish := w.revisions.PublishDatabaseChanges(tc, w.entry, func(string, []string) (func(), error) { return func() {}, nil })

	// Save succeeds on source.go, confirmation is lost -> ReviewUnconfirmed / FileUnknown.
	got, err := reviews.Decide(ctx, item.Intent.PlanID, item.Digest, true, publish)
	testutil.FailErr(t, "decide", err)
	if got.State != workspace.ReviewUnconfirmed || !slices.Equal(got.Results, []workspace.FileResult{workspace.FileUnknown}) {
		t.Fatalf("after decide: state=%q results=%v", got.State, got.Results)
	}
	if ref, isEditor := native.ParseEditorReviewRef(got.JournalIDs[0]); !isEditor || !ref.Valid() || ref.DocumentID != targetDoc.ID {
		t.Fatalf("journal ref = %q, want valid editor ref for %q", got.JournalIDs[0], targetDoc.ID)
	}

	// Remove source.go on disk while targetDoc remains open, then supersede
	// source.go by renaming mover.go onto it, cascade-deleting targetDoc's receipt.
	testutil.FailErr(t, "remove source on disk", os.Remove(filepath.Join(w.f.Dir, "source.go")))
	renameOp := uuid.NewString()
	intentID, err := edService.PrepareRetarget(ctx, proj, projectsource.SourceRenamePlan{
		OperationID: renameOp, RootID: "r1", From: "mover.go", To: "source.go",
	})
	testutil.FailErr(t, "prepare retarget", err)
	_, err = w.mutations.Rename(ctx, renameOp, proj, projectsource.SourceRenameRequest{
		RootID: "r1", From: "mover.go", To: "source.go",
	})
	testutil.FailErr(t, "rename mover onto source", err)
	testutil.FailErr(t, "reconcile retarget", edService.ReconcileRetarget(ctx, intentID))

	// Check before reopening: superseded document must stay unknown, never not saved.
	checked, err := reviews.Reconcile(ctx, item.Intent.PlanID, item.Digest, native.ObserveReviewedPublication(tc, w.entry))
	testutil.FailErr(t, "reconcile after supersede", err)
	if checked.State != workspace.ReviewUnconfirmed || !slices.Equal(checked.Results, []workspace.FileResult{workspace.FileUnknown}) {
		t.Fatalf("after supersede reconcile: state=%q results=%v", checked.State, checked.Results)
	}

	// Check once more after reopening a fresh editordoc.Service on the same store.
	reopenedLedger := sourceledger.New(w.f.Database, ledgerDir, sourceledger.Timing{})
	reopenedEd := editordoc.New(editordoc.NewStoreAt(w.f.Database, edStoreDir), reopenedLedger, reopenedLedger.History, reconcileRootSource{p: proj}, documentcore.New)
	t.Cleanup(func() { testutil.FailErr(t, "close reopened editordoc", reopenedEd.Close(context.Background())) })
	tcReopened := tc
	tcReopened.Source.EditorDocuments = &reconcileTestEditorDocs{
		workspaceDrafts: newWorkspaceDrafts(),
		service:         reopenedEd,
		editorPath:      "source.go",
	}
	rechecked, err := reviews.Reconcile(ctx, item.Intent.PlanID, item.Digest, native.ObserveReviewedPublication(tcReopened, w.entry))
	testutil.FailErr(t, "reconcile after reopen", err)
	if rechecked.State != workspace.ReviewUnconfirmed || !slices.Equal(rechecked.Results, []workspace.FileResult{workspace.FileUnknown}) {
		t.Fatalf("after reopen reconcile: state=%q results=%v", rechecked.State, rechecked.Results)
	}

	// An operation that never began on the surviving document stays not saved.
	neverBegan := native.EditorReviewRef{DocumentID: moverDoc.ID, OperationID: uuid.NewString()}.String()
	if applied, settled := native.ObserveReviewedPublication(tcReopened, w.entry)(ctx, neverBegan); applied || !settled {
		t.Fatalf("never-started op on live document = (%v, %v), want (false, true)", applied, settled)
	}
}

func TestEditorReviewRefRoundTripAndValidation(t *testing.T) {
	ref := native.EditorReviewRef{DocumentID: "doc-1", OperationID: "op-2"}
	if !ref.Valid() {
		t.Fatalf("expected valid ref, got invalid: %+v", ref)
	}
	encoded := ref.String()
	parsed, isEditor := native.ParseEditorReviewRef(encoded)
	if !isEditor || !parsed.Valid() || parsed != ref {
		t.Fatalf("ParseEditorReviewRef(%q) = (%+v, %v), want (%+v, true)", encoded, parsed, isEditor, ref)
	}
	for _, raw := range []string{
		"editor/only-op",
		"editor//op",
		"editor/doc/",
		"editor/doc/op/extra",
		"editor/",
	} {
		parsed, isEditor := native.ParseEditorReviewRef(raw)
		if !isEditor || parsed.Valid() {
			t.Fatalf("ParseEditorReviewRef(%q) = (%+v, %v), want (invalid, true)", raw, parsed, isEditor)
		}
	}
	if parsed, isEditor := native.ParseEditorReviewRef("disk-op-1"); isEditor || parsed.Valid() {
		t.Fatalf("ParseEditorReviewRef(disk-op-1) = (%+v, %v), want (zero, false)", parsed, isEditor)
	}
}
