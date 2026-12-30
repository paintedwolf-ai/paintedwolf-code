package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/editordoc/editordoctest"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type adapterRoots struct{ p *project.Project }

func (r adapterRoots) Get(context.Context, string) (*project.Project, error) { return r.p, nil }

func newAdapterFixture(t *testing.T) (editorDocumentsAdapter, *editordoc.Service, *project.Project, string) {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "store.db")
	root := t.TempDir()
	projectID, rootID := testdbseed.DefaultProjectID, uuid.NewString()
	testdbseed.InsertProjectRootWithID(t, sqlDB, projectID, rootID, root)
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(root, "a.txt"), []byte("base\n"), 0o644))
	p := &project.Project{ID: projectID, Roots: []project.Root{{ID: rootID, ProjectID: projectID, Path: root, IsPrimary: true}}}
	sourceHistory12 := sourceledger.New(sqlDB, t.TempDir(), sourceledger.Timing{})
	service := editordoc.New(editordoctest.NewStore(sqlDB), sourceHistory12, sourceHistory12.History, adapterRoots{p: p}, documentcore.New)
	return editorDocumentsAdapter{service: service}, service, p, rootID
}

// The adapter presents an open document's text and identity, and a stale
// apply as the tools' own moved sentinel.
func TestEditorDocumentsAdapterServesAndLandsDocuments(t *testing.T) {
	adapter, service, p, rootID := newAdapterFixture(t)
	ctx := t.Context()
	if _, ok, err := adapter.OpenDocument(ctx, p.ID, p.SourceBranch, rootID, "a.txt"); err != nil || !ok {
		t.Fatalf("closed path did not start a document: ok=%v err=%v", ok, err)
	}
	opened, err := service.Open(ctx, p, "a.txt", rootID, "", "window", nil)
	testutil.FailErr(t, "open", err)
	typed, err := service.ReplaceSnapshot(ctx, opened.ID, p.ID, editordoc.SnapshotReplacement{DocumentCommand: editordoc.DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: opened.Revision}, Content: "typed\n", EOL: "lf", MixedEOL: false})
	testutil.FailErr(t, "type", err)

	doc, ok, err := adapter.OpenDocument(ctx, p.ID, p.SourceBranch, rootID, "a.txt")
	testutil.FailErr(t, "open document", err)
	if !ok || doc.Text != "typed\n" || !doc.Dirty || doc.Revision != typed.Revision || doc.SHA256 == typed.BaseSHA256 {
		t.Fatalf("document = %+v", doc)
	}
	dirty, err := adapter.DirtyDocuments(ctx, p.ID, p.SourceBranch)
	testutil.FailErr(t, "dirty documents", err)
	if len(dirty) != 1 || dirty[0].Path != "a.txt" || dirty[0].RootID != rootID || dirty[0].Text != "typed\n" {
		t.Fatalf("dirty = %+v", dirty)
	}

	_, err = adapter.ApplyAgentEdit(ctx, p.ID, tools.EditorDocumentEdit{
		DocumentID: doc.ID, ExpectedRevision: doc.Revision - 1, Content: "stale\n", OperationID: uuid.NewString(),
	})
	if !errors.Is(err, tools.ErrEditorDocumentMoved) {
		t.Fatalf("stale apply = %v, want ErrEditorDocumentMoved", err)
	}
	applied, err := adapter.ApplyAgentEdit(ctx, p.ID, tools.EditorDocumentEdit{
		DocumentID: doc.ID, ExpectedRevision: doc.Revision, Content: "typed agent\n", OperationID: uuid.NewString(),
		SessionID: "chat", Turn: 2, ToolCallID: "call", ToolName: "edit",
	})
	testutil.FailErr(t, "apply", err)
	if !applied.Saved || applied.Document.Dirty || applied.Document.Text != "typed agent\n" || applied.Document.SHA256 == doc.SHA256 {
		t.Fatalf("applied = %+v", applied)
	}
	raw, err := os.ReadFile(filepath.Join(p.Roots[0].Path, "a.txt"))
	testutil.FailErr(t, "read disk", err)
	if string(raw) != "typed agent\n" {
		t.Fatalf("disk = %q", raw)
	}
}

func TestAgentBasisAdvancesOnlyForTextTheAgentProposed(t *testing.T) {
	adapter, service, p, rootID := newAdapterFixture(t)
	read, _, err := adapter.OpenDocument(t.Context(), p.ID, p.SourceBranch, rootID, "a.txt")
	testutil.FailErr(t, "read base", err)
	adapter.RememberAgentRead(p.ID, "chat-a", read)
	_, err = service.ReplaceSnapshot(t.Context(), read.ID, p.ID, editordoc.SnapshotReplacement{
		DocumentCommand: editordoc.DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: read.Revision}, Content: "base\nhuman typing\n", EOL: "lf",
	})
	testutil.FailErr(t, "concurrent typing", err)
	basis, err := adapter.AgentReadBase(t.Context(), p.ID, "chat-a", read.ID, nil)
	testutil.FailErr(t, "agent basis", err)
	// The response's frozen set holds the same basis; a later write in the
	// response advances it only when the result is the agent's own text.
	frozen := tools.NewAgentReadBases(adapter.FreezeAgentReads(p.ID, "chat-a"))
	merge := tools.EditorDocumentEdit{DocumentID: basis.ID, ExpectedRevision: basis.Revision, SessionID: "chat-a", OperationID: uuid.NewString(), Content: "BASE\n"}
	applied, err := adapter.ApplyAgentEdit(t.Context(), p.ID, merge)
	testutil.FailErr(t, "merge proposal", err)
	if applied.Document.Text != "BASE\nhuman typing\n" {
		t.Fatalf("lost human text: %q", applied.Document.Text)
	}
	adapter.AdvanceAgentRead(p.ID, "chat-a", frozen, merge, applied.Document)
	if _, err := adapter.AgentReadBase(t.Context(), p.ID, "chat-a", read.ID, nil); !errors.Is(err, tools.ErrEditorReadRequired) {
		t.Fatalf("unseen merged text became a read: %v", err)
	}
	if _, err := adapter.AgentReadBase(t.Context(), p.ID, "chat-a", read.ID, frozen); !errors.Is(err, tools.ErrEditorReadRequired) {
		t.Fatalf("merged text stayed a basis for the same response: %v", err)
	}
	adapter.RememberAgentRead(p.ID, "chat-a", applied.Document)
	frozen = tools.NewAgentReadBases(adapter.FreezeAgentReads(p.ID, "chat-a"))
	own := tools.EditorDocumentEdit{DocumentID: read.ID, ExpectedRevision: applied.Document.Revision, SessionID: "chat-a", OperationID: uuid.NewString(), Content: "UPDATED\nhuman typing\n"}
	applied, err = adapter.ApplyAgentEdit(t.Context(), p.ID, own)
	testutil.FailErr(t, "edit known current text", err)
	adapter.AdvanceAgentRead(p.ID, "chat-a", frozen, own, applied.Document)
	basis, err = adapter.AgentReadBase(t.Context(), p.ID, "chat-a", read.ID, nil)
	testutil.FailErr(t, "advance known basis", err)
	if basis.Text != applied.Document.Text || basis.Revision != applied.Document.Revision {
		t.Fatalf("own result not retained: %+v", basis)
	}
	basis, err = adapter.AgentReadBase(t.Context(), p.ID, "chat-a", read.ID, frozen)
	testutil.FailErr(t, "advance frozen basis", err)
	if basis.Revision != applied.Document.Revision {
		t.Fatalf("the response cannot edit the text it just wrote: %+v", basis)
	}
}

// A metadata visitor reserves space for the revision it will open. Compare
// the counted UTF-8 bytes against the pinned text across growth, shrinkage
// and an empty but still unsaved document.
func TestEditorDocumentInventoryMatchesPinnedRevisions(t *testing.T) {
	adapter, service, p, rootID := newAdapterFixture(t)
	ctx := t.Context()
	doc, err := service.Open(ctx, p, "a.txt", rootID, "", "window", nil)
	testutil.FailErr(t, "open", err)
	for _, content := range []string{"Δοκιμή 👋\n", "é", ""} {
		doc, err = service.ReplaceSnapshot(ctx, doc.ID, p.ID, editordoc.SnapshotReplacement{
			DocumentCommand: editordoc.DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: doc.Revision},
			Content:         content, EOL: "lf",
		})
		testutil.FailErr(t, "type", err)
		var states []tools.EditorDocumentState
		err = adapter.VisitUnsavedDocuments(ctx, p.ID, p.SourceBranch, rootID, "", true, func(state tools.EditorDocumentState) error {
			states = append(states, state)
			return nil
		})
		testutil.FailErr(t, "enumerate revisions", err)
		want := tools.EditorDocumentState{
			ID: doc.ID, RootID: rootID, Path: doc.Path, Revision: doc.Revision,
			BaseSHA256: doc.BaseSHA256, Absent: doc.Absent, DraftBytes: int64(len(content)), BaseBytes: int64(len(doc.BaseContent)),
		}
		if len(states) != 1 || states[0] != want {
			t.Fatalf("inventory %+v, want %+v", states, want)
		}
		pinned, err := adapter.ReadPinnedDocument(ctx, p.ID, states[0].ID, states[0].Revision)
		testutil.FailErr(t, "read inventoried revision", err)
		live, open, err := adapter.OpenDocument(ctx, p.ID, p.SourceBranch, rootID, doc.Path)
		testutil.FailErr(t, "open same revision", err)
		if !open {
			t.Fatal("inventoried document unavailable")
		}
		for _, view := range []tools.EditorDocumentText{pinned, live} {
			if view.Text != content || !view.Dirty || view.ID != want.ID || view.RootID != want.RootID ||
				view.Path != want.Path || view.Revision != want.Revision || view.BaseSHA256 != want.BaseSHA256 || view.Absent != want.Absent {
				t.Fatalf("document metadata differs from inventory for revision %d", doc.Revision)
			}
		}
		dirty, err := adapter.DirtyDocuments(ctx, p.ID, p.SourceBranch)
		testutil.FailErr(t, "list dirty drafts", err)
		if len(dirty) != 1 || dirty[0] != (tools.EditorDocumentPath{RootID: want.RootID, Path: want.Path, Text: content}) {
			t.Fatalf("dirty paths disagree with inventory for revision %d", doc.Revision)
		}
		err = adapter.VisitAgentPublications(ctx, p.ID, p.SourceBranch, "agent", 1, "call", func(tools.EditorDocumentPublicationCandidate) error {
			t.Error("human draft offered for automatic publication")
			return nil
		})
		testutil.FailErr(t, "check publication candidates", err)
	}
}

func TestDocumentEditErrorPreservesCurrentRevisionAndDiskState(t *testing.T) {
	adapter, service, p, rootID := newAdapterFixture(t)
	ctx := t.Context()
	opened, err := service.Open(ctx, p, "a.txt", rootID, "", "window", nil)
	testutil.FailErr(t, "open", err)

	// Person edits the document while an agent edit is under review at opened.Revision.
	typed, err := service.ReplaceSnapshot(ctx, opened.ID, p.ID, editordoc.SnapshotReplacement{
		DocumentCommand: editordoc.DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: opened.Revision},
		Content:         "person text\n", EOL: "lf",
	})
	testutil.FailErr(t, "person edit", err)

	_, err = adapter.ApplyAgentEdit(ctx, p.ID, tools.EditorDocumentEdit{
		DocumentID:       opened.ID,
		ExpectedRevision: opened.Revision,
		ReviewedRevision: opened.Revision,
		Content:          "agent text\n",
		OperationID:      uuid.NewString(),
	})
	var moved *tools.EditorDocumentMoved
	if !errors.As(err, &moved) {
		t.Fatalf("reviewed revision mismatch = %v, want *tools.EditorDocumentMoved", err)
	}
	if moved.DocumentID != opened.ID || moved.Expected != opened.Revision || moved.Current != typed.Revision {
		t.Fatalf("moved = %+v, want doc=%s expected=%d current=%d", moved, opened.ID, opened.Revision, typed.Revision)
	}
	current, ok, err := adapter.OpenDocument(ctx, p.ID, p.SourceBranch, rootID, "a.txt")
	testutil.FailErr(t, "reopen", err)
	if !ok || current.Text != "person text\n" {
		t.Fatalf("person text lost: %+v", current)
	}

	// File changed on disk outside the open document preserves DocumentID, CurrentRevision, and DiskSHA256.
	testutil.FailErr(t, "write external", os.WriteFile(filepath.Join(p.Roots[0].Path, "a.txt"), []byte("external\n"), 0o644))
	_, err = adapter.ApplyAgentEdit(ctx, p.ID, tools.EditorDocumentEdit{
		DocumentID:       opened.ID,
		ExpectedRevision: typed.Revision,
		Content:          "agent text\n",
		OperationID:      uuid.NewString(),
		Pin:              &tools.EditorDocumentPin{Revision: typed.Revision, BaseSHA256: typed.BaseSHA256},
	})
	var fileChanged *tools.EditorFileChanged
	if !errors.As(err, &fileChanged) {
		t.Fatalf("external disk change = %v, want *tools.EditorFileChanged", err)
	}
	if fileChanged.DocumentID != opened.ID || fileChanged.CurrentRevision != typed.Revision || fileChanged.DiskSHA256 == "" || fileChanged.DiskSHA256 == typed.BaseSHA256 || fileChanged.DiskAbsent {
		t.Fatalf("fileChanged = %+v, want doc=%s rev=%d new disk sha", fileChanged, opened.ID, typed.Revision)
	}
}

type openHookEditorDocuments struct {
	tools.EditorDocuments
	afterOpen func(ctx context.Context) error
}

func (w *openHookEditorDocuments) OpenDocument(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, path string) (tools.EditorDocumentText, bool, error) {
	doc, ok, err := w.EditorDocuments.OpenDocument(ctx, projectID, branch, rootID, path)
	if err == nil && ok && w.afterOpen != nil {
		hook := w.afterOpen
		w.afterOpen = nil
		if hookErr := hook(ctx); hookErr != nil {
			return tools.EditorDocumentText{}, false, hookErr
		}
	}
	return doc, ok, err
}

// When a person types another line between OpenDocument and PreviewAgentEdits,
// PublishDraft records the edit from the reviewed Before text so the recorded
// diff contains only the program's lines.
func TestPublishDraftRecordsOnlyProgramDiffWhenPersonTypesBeforePreview(t *testing.T) {
	adapter, service, p, rootID := newAdapterFixture(t)
	ctx := t.Context()
	testutil.FailErr(t, "seed multi-line", os.WriteFile(filepath.Join(p.Roots[0].Path, "a.txt"), []byte("line1\nline2\nline3\n"), 0o644))
	opened, err := service.Open(ctx, p, "a.txt", rootID, "", "window", nil)
	testutil.FailErr(t, "open", err)

	docs := &openHookEditorDocuments{
		EditorDocuments: adapter,
		afterOpen: func(ctx context.Context) error {
			_, err := service.ReplaceSnapshot(ctx, opened.ID, p.ID, editordoc.SnapshotReplacement{
				DocumentCommand: editordoc.DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: opened.Revision},
				Content:         "person line\nline1\nline2\nline3\n",
				EOL:             "lf",
			})
			return err
		},
	}

	out := &tools.ToolInvocationOut{}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: p.ID, SessionID: "sess-1", ToolCallID: "call-1"},
		Source: tools.InvocationSource{
			SourceWorkspaceKind: api.SourceWorkspaceKindProject,
			ActiveRootID:        rootID,
			Roots:               []projectroot.RootRef{{ID: rootID, Label: "workspace", Path: p.Roots[0].Path}},
			EditorDocuments:     docs,
		},
		Files:   tools.InvocationFiles{FileChangeReview: func(context.Context, []tools.FileChange) error { return nil }},
		Effects: tools.InvocationEffects{Out: out},
	}
	baseRev := pythondocuments.DocumentRevision{
		RootID:           rootID,
		DocumentID:       opened.ID,
		DocumentRevision: strconv.FormatInt(opened.Revision, 10),
		DiskSHA256:       opened.BaseSHA256,
	}
	_, handled, err := toolhost.NewEditorDocumentsBridge(tc).PublishDraft(ctx, rootID, "", "a.txt", baseRev, []byte("line1\nline2\nprogram line\n"))
	testutil.FailErr(t, "PublishDraft", err)
	if !handled {
		t.Fatal("PublishDraft handled = false, want true")
	}
	if len(out.FileEdits) != 1 {
		t.Fatalf("recorded FileEdits = %+v, want 1", out.FileEdits)
	}
	rec := out.FileEdits[0]
	wantBefore := "person line\nline1\nline2\nline3\n"
	wantAfter := "person line\nline1\nline2\nprogram line\n"
	if rec.Before == nil || *rec.Before != wantBefore || rec.After != wantAfter {
		var gotBefore string
		if rec.Before != nil {
			gotBefore = *rec.Before
		}
		t.Fatalf("recorded edit before=%q after=%q, want before=%q after=%q", gotBefore, rec.After, wantBefore, wantAfter)
	}
}

// If the file on disk is replaced by a binary file while review is open, the
// conflict does not report the old BaseSHA256 as the present file state on disk.
func TestBinaryReplacementWhileReviewOpenDoesNotReportOldBaseSHA(t *testing.T) {
	adapter, service, p, rootID := newAdapterFixture(t)
	ctx := t.Context()
	opened, err := service.Open(ctx, p, "a.txt", rootID, "", "window", nil)
	testutil.FailErr(t, "open", err)
	oldSHA := opened.BaseSHA256

	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: p.ID, SessionID: "sess-1", ToolCallID: "call-2"},
		Source: tools.InvocationSource{
			SourceWorkspaceKind: api.SourceWorkspaceKindProject,
			ActiveRootID:        rootID,
			Roots:               []projectroot.RootRef{{ID: rootID, Label: "workspace", Path: p.Roots[0].Path}},
			EditorDocuments:     adapter,
		},
		Files: tools.InvocationFiles{FileChangeReview: func(ctx context.Context, _ []tools.FileChange) error {
			if err := os.WriteFile(filepath.Join(p.Roots[0].Path, "a.txt"), []byte{0x00, 0x01, 0x02, 0xff}, 0o644); err != nil {
				return err
			}
			return service.ObserveExternal(ctx, p, []editordoc.PathRef{{RootID: rootID, Path: "a.txt"}})
		}},
		Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}
	baseRev := pythondocuments.DocumentRevision{
		RootID:           rootID,
		DocumentID:       opened.ID,
		DocumentRevision: strconv.FormatInt(opened.Revision, 10),
		DiskSHA256:       oldSHA,
	}
	_, handled, err := toolhost.NewEditorDocumentsBridge(tc).PublishDraft(ctx, rootID, "", "a.txt", baseRev, []byte("program text\n"))
	if !handled {
		t.Fatal("PublishDraft handled = false, want true")
	}
	var conflictErr *pythondocuments.RevisionConflictError
	if !errors.As(err, &conflictErr) {
		t.Fatalf("PublishDraft = %v, want *pythondocuments.RevisionConflictError", err)
	}
	if strings.Contains(conflictErr.Conflict.ActualRevision, oldSHA) {
		t.Fatalf("ActualRevision %q must not name old BaseSHA256 %q as present disk state", conflictErr.Conflict.ActualRevision, oldSHA)
	}
	wantRev := opened.Revision + 1
	wantActual := "doc=" + opened.ID + "|rev=" + strconv.FormatInt(wantRev, 10)
	if conflictErr.Conflict.ActualRevision != wantActual {
		t.Fatalf("ActualRevision = %q, want %q", conflictErr.Conflict.ActualRevision, wantActual)
	}

	_, err = adapter.ApplyAgentEdit(ctx, p.ID, tools.EditorDocumentEdit{
		DocumentID:       opened.ID,
		ExpectedRevision: opened.Revision,
		Content:          "program text\n",
		OperationID:      uuid.NewString(),
		Pin:              &tools.EditorDocumentPin{Revision: opened.Revision, BaseSHA256: oldSHA},
	})
	var fileChanged *tools.EditorFileChanged
	if !errors.As(err, &fileChanged) {
		t.Fatalf("ApplyAgentEdit = %v, want *tools.EditorFileChanged", err)
	}
	if fileChanged.DiskSHA256 != "" || fileChanged.DiskAbsent || fileChanged.CurrentRevision != wantRev {
		t.Fatalf("fileChanged = %+v, want empty DiskSHA256, DiskAbsent=false, CurrentRevision=%d", fileChanged, wantRev)
	}
}
