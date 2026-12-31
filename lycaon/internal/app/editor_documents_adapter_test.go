package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/editordoc/editordoctest"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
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
	t.Cleanup(func() { _ = service.Close(context.Background()) })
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
	if !ok || doc.Text != "typed\n" || doc.IsItsFile || doc.Revision != typed.Revision || doc.SHA256 == typed.BaseSHA256 {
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
	if !applied.Saved || !applied.Document.IsItsFile || applied.Document.Text != "typed agent\n" {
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
		pinnedFile, err := adapter.DraftFile(ctx, p.ID, states[0].ID, states[0].Revision)
		testutil.FailErr(t, "read inventoried revision", err)
		pinned := pinnedFile.Document
		live, open, err := adapter.OpenDocument(ctx, p.ID, p.SourceBranch, rootID, doc.Path)
		testutil.FailErr(t, "open same revision", err)
		if !open {
			t.Fatal("inventoried document unavailable")
		}
		for _, view := range []tools.EditorDocumentText{pinned, live} {
			if view.Text != content || view.IsItsFile || view.ID != want.ID || view.RootID != want.RootID ||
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

	// Pinning an earlier revision N must return its retained bytes and identity
	// even after the document advances to revision N+1.
	textN := "retained-revision-N\n"
	doc, err = service.ReplaceSnapshot(ctx, doc.ID, p.ID, editordoc.SnapshotReplacement{
		DocumentCommand: editordoc.DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: doc.Revision},
		Content:         textN, EOL: "lf",
	})
	testutil.FailErr(t, "seed revision N", err)
	pinnedRev := doc.Revision
	if _, err := adapter.ReadPinnedDocument(ctx, p.ID, doc.ID, pinnedRev); err != nil {
		t.Fatalf("initial ReadPinnedDocument(rev %d): %v", pinnedRev, err)
	}
	textNext := "newer-live-revision-N+1\n"
	docNext, err := service.ReplaceSnapshot(ctx, doc.ID, p.ID, editordoc.SnapshotReplacement{
		DocumentCommand: editordoc.DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: pinnedRev},
		Content:         textNext, EOL: "lf",
	})
	testutil.FailErr(t, "advance to revision N+1", err)
	retained, err := adapter.ReadPinnedDocument(ctx, p.ID, doc.ID, pinnedRev)
	testutil.FailErr(t, "ReadPinnedDocument older revision N", err)
	liveNext, open, err := adapter.OpenDocument(ctx, p.ID, p.SourceBranch, rootID, doc.Path)
	testutil.FailErr(t, "OpenDocument live revision N+1", err)
	if !open || liveNext.Revision != docNext.Revision || liveNext.Text != textNext {
		t.Fatalf("live control = (%+v, open=%v), want rev=%d text=%q", liveNext, open, docNext.Revision, textNext)
	}
	if retained.ID != doc.ID || retained.Revision != pinnedRev || retained.Text != textN {
		t.Fatalf("ReadPinnedDocument(rev %d) = %+v, want retained text %q at rev %d", pinnedRev, retained, textN, pinnedRev)
	}
}

func TestPythonStatUsesProductionEditorAdapterWithoutOpeningDocuments(t *testing.T) {
	adapter, service, p, rootID := newAdapterFixture(t)
	ctx := t.Context()
	rootDir := p.Roots[0].Path

	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{
			ProjectID:  p.ID,
			SessionID:  "sess-stat",
			UserTurn:   1,
			ToolCallID: "call-stat",
		},
		Source: tools.InvocationSource{
			SourceWorkspaceKind: api.SourceWorkspaceKindProject,
			ProjectSourceBranch: p.SourceBranch,
			ActiveRootID:        rootID,
			EditorDocuments:     adapter,
		},
	}
	roots := []pythondocuments.HostRootConfig{{ID: rootID, Branch: string(p.SourceBranch), Dir: rootDir}}
	bridge := toolhost.NewEditorDocumentsBridge(ctx, tc, roots)
	if bridge == nil {
		t.Fatal("NewEditorDocumentsBridge returned nil")
	}
	store := pythondocuments.NewHostDocumentStore(roots, bridge, nil)
	overlay := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
		ExecutionID: "exec-stat",
		Store:       store,
		Roots: []pythondocuments.RootSpec{{
			ID:          rootID,
			Label:       "main",
			Branch:      string(p.SourceBranch),
			GuestPath:   "/workspace",
			PhysicalDir: rootDir,
			Default:     true,
		}},
		CWD: "/workspace",
	})
	defer overlay.Close()

	// 1. Stat on a file not open in the editor leaves no document behind.
	info, errno := overlay.Stat(ctx, "/workspace/a.txt")
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Stat(a.txt): %v", errno)
	}
	if info.Size != int64(len("base\n")) {
		t.Fatalf("Stat(a.txt) size = %d, want %d", info.Size, len("base\n"))
	}
	revs, err := adapter.DocumentRevisions(ctx, p.ID)
	testutil.FailErr(t, "list document revisions after stat", err)
	if len(revs) != 0 {
		t.Fatalf("Stat opened documents in editor: %+v", revs)
	}

	// 2. Opening a.txt right after Stat must not look like two versions in Matches.
	target := pythonruntime.CanonicalTarget{
		Namespace: pythonruntime.NamespaceWorkspace,
		RootID:    rootID,
		Branch:    string(p.SourceBranch),
		RelPath:   "a.txt",
	}
	statSnap, errno := store.StatDocument(ctx, target)
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("StatDocument(a.txt): %v", errno)
	}
	readSnap, errno := store.ReadDocument(ctx, target)
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("ReadDocument(a.txt): %v", errno)
	}
	defer func() { _ = readSnap.Text.Close() }()
	if !statSnap.Revision.Matches(readSnap.Revision) {
		t.Fatalf("stat revision %+v did not match subsequent read revision %+v", statSnap.Revision, readSnap.Revision)
	}

	// 3. An unsaved draft reports its own size on Stat.
	opened, err := service.Open(ctx, p, "a.txt", rootID, "", "window", nil)
	testutil.FailErr(t, "open a.txt in editor", err)
	draftContent := "typed longer unsaved draft\n"
	_, err = service.ReplaceSnapshot(ctx, opened.ID, p.ID, editordoc.SnapshotReplacement{
		DocumentCommand: editordoc.DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: opened.Revision},
		Content:         draftContent,
		EOL:             "lf",
	})
	testutil.FailErr(t, "edit a.txt draft", err)
	draftSnap, errno := store.StatDocument(ctx, target)
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("StatDocument(a.txt draft): %v", errno)
	}
	if draftSnap.Size != int64(len(draftContent)) || !draftSnap.Revision.UnsavedDraft {
		t.Fatalf("unsaved draft stat = size:%d unsaved:%t, want size:%d unsaved:true", draftSnap.Size, draftSnap.Revision.UnsavedDraft, len(draftContent))
	}

	// 4. An unsaved file absent on disk still exists on Stat with its draft size.
	testutil.FailErr(t, "seed new.txt", os.WriteFile(filepath.Join(rootDir, "new.txt"), []byte("tmp\n"), 0o644))
	newOpened, err := service.Open(ctx, p, "new.txt", rootID, "", "window", nil)
	testutil.FailErr(t, "open new.txt in editor", err)
	newContent := "hello unsaved new file\n"
	_, err = service.ReplaceSnapshot(ctx, newOpened.ID, p.ID, editordoc.SnapshotReplacement{
		DocumentCommand: editordoc.DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: newOpened.Revision},
		Content:         newContent,
		EOL:             "lf",
	})
	testutil.FailErr(t, "edit new.txt draft", err)
	testutil.FailErr(t, "remove new.txt from disk", os.Remove(filepath.Join(rootDir, "new.txt")))
	testutil.FailErr(t, "observe new.txt deletion", service.ObserveExternal(ctx, p, []editordoc.PathRef{{RootID: rootID, Path: "new.txt"}}))
	newSnap, errno := store.StatDocument(ctx, pythonruntime.CanonicalTarget{
		Namespace: pythonruntime.NamespaceWorkspace,
		RootID:    rootID,
		Branch:    string(p.SourceBranch),
		RelPath:   "new.txt",
	})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("StatDocument(new.txt): %v", errno)
	}
	if newSnap.Size != int64(len(newContent)) || !newSnap.Revision.UnsavedDraft || !newSnap.Revision.Absent {
		t.Fatalf("unsaved new file stat = %+v, want size=%d unsaved=true absent=true", newSnap.Revision, len(newContent))
	}
}
