package editordoc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/pkg/api"
)

type agentFixture struct {
	externalFixture
	recorder *captureRecorder
}

func newAgentFixture(t *testing.T, files map[string]string) agentFixture {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "store.db")
	root := t.TempDir()
	projectID, rootID := testdbseed.DefaultProjectID, uuid.NewString()
	testdbseed.InsertProjectRootWithID(t, sqlDB, projectID, rootID, root)
	for name, content := range files {
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(root, name), []byte(content), 0o644))
	}
	p := &project.Project{ID: projectID, Roots: []project.Root{{ID: rootID, ProjectID: projectID, Path: root, IsPrimary: true}}}
	store := NewStore(sqlDB)
	recorder := &captureRecorder{Store: sourceledger.New(sqlDB, t.TempDir(), sourceledger.Timing{})}
	service := New(store, recorder, recorder.History, fixedRoots{p: p}, documentcore.New)
	closeServiceAtCleanup(t, service)
	changes := &[]Change{}
	service.SetOnChange(func(_ context.Context, c Change) { *changes = append(*changes, c) })
	return agentFixture{
		externalFixture: externalFixture{service: service, store: store, project: p, rootID: rootID, root: root, changes: changes},
		recorder:        recorder,
	}
}

func (f agentFixture) disk(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.root, name))
	testutil.FailErr(t, "read "+name, err)
	return string(raw)
}

func agentEdit(document *Document, content string) AgentEdit {
	return AgentEdit{
		ProjectID: document.ProjectID, DocumentID: document.ID, ExpectedRevision: document.Revision, Content: content,
		OperationID: uuid.NewString(), SessionID: "chat-1", Turn: 4, ToolCallID: "call-1", ToolName: "edit",
	}
}

func TestApplyAgentEditLandsInTheDocumentAndSaves(t *testing.T) {
	f := newAgentFixture(t, map[string]string{"a.go": "package a\n"})
	document := f.open(t, "a.go")
	*f.changes = nil

	result, err := f.service.ApplyAgentEdit(t.Context(), agentEdit(document, "package a\n\nfunc F() {}\n"))
	testutil.FailErr(t, "apply", err)
	if !result.Saved || result.Document.Dirty || result.Document.Draft != "package a\n\nfunc F() {}\n" {
		t.Fatalf("result = %+v", result)
	}
	if got := f.disk(t, "a.go"); got != "package a\n\nfunc F() {}\n" {
		t.Fatalf("disk = %q", got)
	}
	if len(f.recorder.records) != 1 {
		t.Fatalf("ledger records = %d, want 1", len(f.recorder.records))
	}
	record := f.recorder.records[0]
	if record.Origin != api.SourceChangeOriginAgent || record.ToolCallID != "call-1" || record.ToolName != "edit" || record.Turn != 4 || record.SessionID != "chat-1" {
		t.Fatalf("ledger record = %+v, want the agent's tool call", record)
	}
	if len(*f.changes) != 2 || !(*f.changes)[0].ContentChanged {
		t.Fatalf("document transitions = %+v, want accepted text followed by publication", *f.changes)
	}
	if _, err := f.store.Mutation(t.Context(), (*f.changes)[0].Document.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("document id is not a mutation id: %v", err)
	}
}

func TestApplyAgentEditKeepsThePersonsUnsavedEdits(t *testing.T) {
	f := newAgentFixture(t, map[string]string{"a.txt": "one\ntwo\nthree\n"})
	document := f.open(t, "a.txt")
	typed, err := f.service.ReplaceSnapshot(t.Context(), document.ID, f.project.ID, SnapshotReplacement{DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: document.Revision}, Content: "one typed\ntwo\nthree\n", EOL: "lf", MixedEOL: false})
	testutil.FailErr(t, "type", err)

	result, err := f.service.ApplyAgentEdit(t.Context(), agentEdit(typed, "one typed\ntwo\nthree agent\n"))
	testutil.FailErr(t, "apply", err)
	if !result.Saved || f.disk(t, "a.txt") != "one typed\ntwo\nthree agent\n" {
		t.Fatalf("result = %+v disk = %q", result, f.disk(t, "a.txt"))
	}
}

func TestApplyAgentEditRefusesAMovedRevision(t *testing.T) {
	f := newAgentFixture(t, map[string]string{"a.txt": "base\n"})
	document := f.open(t, "a.txt")
	_, err := f.service.ReplaceSnapshot(t.Context(), document.ID, f.project.ID, SnapshotReplacement{DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: document.Revision}, Content: "typed\n", EOL: "lf", MixedEOL: false})
	testutil.FailErr(t, "type", err)

	_, err = f.service.ApplyAgentEdit(t.Context(), agentEdit(document, "agent\n"))
	if !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("apply against a stale revision = %v, want ErrRevisionConflict", err)
	}
	stored, err := f.store.Get(t.Context(), document.ID)
	testutil.FailErr(t, "reload", err)
	if stored.Draft != "typed\n" || f.disk(t, "a.txt") != "base\n" {
		t.Fatalf("stale apply touched state: draft=%q disk=%q", stored.Draft, f.disk(t, "a.txt"))
	}
}

func TestApplyAgentEditOnDivergedDocumentHoldsTheDraft(t *testing.T) {
	f := newAgentFixture(t, map[string]string{"a.txt": "base\n"})
	document := f.open(t, "a.txt")
	typed, err := f.service.ReplaceSnapshot(t.Context(), document.ID, f.project.ID, SnapshotReplacement{DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: document.Revision}, Content: "typed\n", EOL: "lf", MixedEOL: false})
	testutil.FailErr(t, "type", err)
	f.write(t, "a.txt", "outside\xff\n")
	observed, err := f.service.ObserveDisk(t.Context(), f.project, typed.ID, "window")
	testutil.FailErr(t, "observe", err)
	if !observed.Diverged {
		t.Fatal("fixture did not diverge")
	}

	result, err := f.service.ApplyAgentEdit(t.Context(), agentEdit(observed, "typed agent\n"))
	testutil.FailErr(t, "apply", err)
	if result.Saved || !result.Document.Diverged || !result.Document.Dirty || result.Document.Draft != "typed agent\n" {
		t.Fatalf("result = %+v", result)
	}
	if f.disk(t, "a.txt") != "outside\xff\n" {
		t.Fatalf("diverged apply wrote disk: %q", f.disk(t, "a.txt"))
	}
	if len(f.recorder.records) != 0 {
		t.Fatalf("unsaved apply recorded %d ledger rows", len(f.recorder.records))
	}
}

func TestApplyAgentEditDiskRaceBecomesDivergence(t *testing.T) {
	f := newAgentFixture(t, map[string]string{"a.txt": "base\n"})
	document := f.open(t, "a.txt")
	f.write(t, "a.txt", "outside\n")

	result, err := f.service.ApplyAgentEdit(t.Context(), agentEdit(document, "agent\n"))
	testutil.FailErr(t, "apply", err)
	if result.Saved || !result.Document.Diverged || result.Document.Draft != "agent\n" || f.disk(t, "a.txt") != "outside\n" {
		t.Fatalf("result = %+v disk = %q", result, f.disk(t, "a.txt"))
	}
}

func TestDirtyDocumentsListsUnsavedDraftsOnly(t *testing.T) {
	f := newAgentFixture(t, map[string]string{"a.txt": "a\n", "b.txt": "b\n"})
	a := f.open(t, "a.txt")
	f.open(t, "b.txt")
	_, err := f.service.ReplaceSnapshot(t.Context(), a.ID, f.project.ID, SnapshotReplacement{DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: a.Revision}, Content: "a typed\n", EOL: "lf", MixedEOL: false})
	testutil.FailErr(t, "type", err)

	dirty, err := f.service.DirtyDocuments(t.Context(), f.project.ID, f.project.SourceBranch)
	testutil.FailErr(t, "dirty documents", err)
	if len(dirty) != 1 || dirty[0].Path != "a.txt" || dirty[0].Draft != "a typed\n" {
		t.Fatalf("dirty = %+v", dirty)
	}
}

func TestDirtyDraftsForRootBoundsMaterializedBytesAndOmitsCappedPaths(t *testing.T) {
	f := newAgentFixture(t, map[string]string{
		"a.txt": "seed\n",
		"b.txt": "seed\n",
		"c.txt": "seed\n",
	})
	dirtyFile := func(name, content string) {
		t.Helper()
		d := f.open(t, name)
		_, err := f.service.ReplaceSnapshot(t.Context(), d.ID, f.project.ID, SnapshotReplacement{
			DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: d.Revision},
			Content:         content,
			EOL:             "lf",
		})
		testutil.FailErr(t, "dirty "+name, err)
	}
	dirtyFile("a.txt", strings.Repeat("a", 50))
	dirtyFile("b.txt", strings.Repeat("b", 60))
	dirtyFile("c.txt", strings.Repeat("c", 200))

	// Total byte budget 120 admits a.txt (50B) + b.txt (60B) = 110B <= 120B and omits c.txt (200B).
	got, err := f.service.DirtyDraftsForRoot(t.Context(), f.project.ID, f.project.SourceBranch, f.rootID, 10, 500, 120)
	testutil.FailErr(t, "total cap query", err)
	var materializedBytes int
	for _, d := range got.Drafts {
		materializedBytes += len(d.Draft)
	}
	if len(got.Drafts) != 2 || materializedBytes != 110 || len(got.OmittedPaths) != 1 || got.OmittedPaths[0] != "c.txt" {
		t.Fatalf("total cap: drafts=%d bytes=%d omitted=%v, want 2 drafts (110B) + omitted=[c.txt]", len(got.Drafts), materializedBytes, got.OmittedPaths)
	}

	// Row count cap 1 admits only a.txt and omits b.txt + c.txt.
	byCount, err := f.service.DirtyDraftsForRoot(t.Context(), f.project.ID, f.project.SourceBranch, f.rootID, 1, 500, 1000)
	testutil.FailErr(t, "count cap query", err)
	if len(byCount.Drafts) != 1 || byCount.Drafts[0].Path != "a.txt" || len(byCount.OmittedPaths) != 2 {
		t.Fatalf("count cap: drafts=%+v omitted=%v", byCount.Drafts, byCount.OmittedPaths)
	}

	// Per-doc byte cap 55 admits only a.txt (50B) and omits b.txt (60B) + c.txt (200B).
	byDoc, err := f.service.DirtyDraftsForRoot(t.Context(), f.project.ID, f.project.SourceBranch, f.rootID, 10, 55, 1000)
	testutil.FailErr(t, "doc cap query", err)
	if len(byDoc.Drafts) != 1 || byDoc.Drafts[0].Path != "a.txt" || len(byDoc.OmittedPaths) != 2 {
		t.Fatalf("doc cap: drafts=%+v omitted=%v", byDoc.Drafts, byDoc.OmittedPaths)
	}
}

func newLedgerAgentFixture(t *testing.T, files map[string]string) (agentFixture, *sourceledger.Store) {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "store.db")
	root := t.TempDir()
	projectID, rootID := testdbseed.DefaultProjectID, uuid.NewString()
	testdbseed.InsertProjectRootWithID(t, sqlDB, projectID, rootID, root)
	for name, content := range files {
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(root, name), []byte(content), 0o644))
	}
	p := &project.Project{ID: projectID, Roots: []project.Root{{ID: rootID, ProjectID: projectID, Path: root, IsPrimary: true}}}
	store := NewStore(sqlDB)
	ledger := sourceledger.New(sqlDB, t.TempDir(), sourceledger.Timing{})
	service := New(store, ledger, ledger.History, fixedRoots{p: p}, documentcore.New)
	closeServiceAtCleanup(t, service)
	changes := &[]Change{}
	service.SetOnChange(func(_ context.Context, c Change) { *changes = append(*changes, c) })
	return agentFixture{externalFixture: externalFixture{
		service: service, store: store, project: p, rootID: rootID, root: root, changes: changes,
	}}, ledger
}

func divergedDocumentHoldingAnAgentEdit(
	t *testing.T,
	f agentFixture,
	name, agentText string,
) *AgentEditResult {
	t.Helper()
	document := f.open(t, name)
	typed, err := f.service.ReplaceSnapshot(t.Context(), document.ID, f.project.ID, SnapshotReplacement{DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: document.Revision}, Content: "typed\n", EOL: "lf", MixedEOL: false})
	testutil.FailErr(t, "type", err)
	f.write(t, name, "outside\xff\n")
	observed, err := f.service.ObserveDisk(t.Context(), f.project, typed.ID, "window")
	testutil.FailErr(t, "observe", err)
	if !observed.Diverged {
		t.Fatal("fixture did not diverge")
	}
	result, err := f.service.ApplyAgentEdit(t.Context(), agentEdit(observed, agentText))
	testutil.FailErr(t, "apply", err)
	return result
}

func TestApplyAgentEditOnDivergedDocumentRetainsTheEdit(t *testing.T) {
	f, ledger := newLedgerAgentFixture(t, map[string]string{"a.txt": "base\n"})
	result := divergedDocumentHoldingAnAgentEdit(t, f, "a.txt", "typed agent\n")

	if result.Saved || result.HeldVersionID == "" {
		t.Fatalf("result = %+v, want a held edit with a retained state", result)
	}
	if result.Document.HeldAgentVersionID != result.HeldVersionID {
		t.Fatalf("document names %q, want the retained state %q",
			result.Document.HeldAgentVersionID, result.HeldVersionID)
	}
	versions, err := ledger.History.QueryFileVersions(t.Context(), f.project.ID, result.Document.FileID, 10, 0)
	testutil.FailErr(t, "versions", err)
	var held *sourceledger.Version
	for i := range versions.Versions {
		if versions.Versions[i].ID == result.HeldVersionID {
			held = &versions.Versions[i]
		}
	}
	if held == nil {
		t.Fatalf("the held edit is not among the %d retained states", len(versions.Versions))
	}
	if held.Landing != sourceledger.LandingEditorDocument || held.Origin != api.SourceChangeOriginAgent ||
		held.Cause != sourceledger.CauseAgentEditHeld || held.ToolCallID != "call-1" {
		t.Fatalf("held state = %+v, want the agent's tool call", *held)
	}
	if held.EffectID != "" || held.Op != "" {
		t.Fatalf("held state names an effect: %+v — nothing reached the working file", *held)
	}
	restorable, err := ledger.History.ReadRestorableVersion(t.Context(), f.project.ID, result.HeldVersionID)
	testutil.FailErr(t, "read restorable", err)
	if text, err := restorable.Text(); err != nil || text != "typed agent\n" {
		t.Fatalf("restorable text = %q, %v, want the held edit", text, err)
	}
	if f.disk(t, "a.txt") != "outside\xff\n" {
		t.Fatalf("held apply wrote disk: %q", f.disk(t, "a.txt"))
	}
}

func TestDiscardLeavesTheHeldEditRestorable(t *testing.T) {
	f, ledger := newLedgerAgentFixture(t, map[string]string{"a.txt": "base\n"})
	result := divergedDocumentHoldingAnAgentEdit(t, f, "a.txt", "typed agent\n")

	discarded, err := f.service.Discard(t.Context(), result.Document.ID, f.project.ID, DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: result.Document.Revision})
	testutil.FailErr(t, "discard", err)
	if discarded.HeldAgentVersionID != "" || discarded.Dirty {
		t.Fatalf("discarded document = %+v, want the draft back at its base", discarded)
	}
	restorable, err := ledger.History.ReadRestorableVersion(t.Context(), f.project.ID, result.HeldVersionID)
	testutil.FailErr(t, "read restorable", err)
	if text, err := restorable.Text(); err != nil || text != "typed agent\n" {
		t.Fatalf("discard destroyed the held edit: text = %q, %v", text, err)
	}
}

func TestAgentPublicationKeepsHumanAuthorshipInOneSave(t *testing.T) {
	f := newAgentFixture(t, map[string]string{"a.txt": "one\ntwo\n"})
	document := f.open(t, "a.txt")
	typed, err := f.service.ReplaceSnapshot(t.Context(), document.ID, f.project.ID, SnapshotReplacement{
		DocumentCommand: DocumentCommand{ClientID: "window", SessionID: "person-chat", Turn: 3, OperationID: uuid.NewString(), ExpectedRevision: document.Revision},
		Content:         "one typed\ntwo\n", EOL: "lf"})
	testutil.FailErr(t, "type", err)
	result, err := f.service.ApplyAgentEdit(t.Context(), agentEdit(typed, "one typed\ntwo agent\n"))
	testutil.FailErr(t, "apply", err)
	if !result.Saved || len(f.recorder.records) != 1 {
		t.Fatalf("shared publication = %+v, records %d", result, len(f.recorder.records))
	}
	publication := f.recorder.records[0]
	if string(publication.Before) != "one\ntwo\n" || string(publication.After) != "one typed\ntwo agent\n" || publication.TextAfter == nil {
		t.Fatalf("publication split authors into physical versions: %+v", publication)
	}
	contributions, err := f.recorder.Comparisons.DocumentContributions(t.Context(), document.ID, result.Document.Epoch, sourceledger.ContributionSelection{ThroughRevision: publication.TextAfter.Revision, Inserted: publication.TextAfter.Spans})
	testutil.FailErr(t, "read authorship", err)
	if len(contributions) != 2 || contributions[0].Origin != api.SourceChangeOriginUser || contributions[0].SessionID != "person-chat" || contributions[0].Turn != 3 ||
		contributions[1].Origin != api.SourceChangeOriginAgent || contributions[1].SessionID != "chat-1" {
		t.Fatalf("publication flattened human authorship: %+v", contributions)
	}
}

func TestApplyAgentEditOnCleanDocumentRecordsOnlyTheAgent(t *testing.T) {
	f := newAgentFixture(t, map[string]string{"a.txt": "base\n"})
	document := f.open(t, "a.txt")

	result, err := f.service.ApplyAgentEdit(t.Context(), agentEdit(document, "agent\n"))
	testutil.FailErr(t, "apply", err)
	if !result.Saved || result.HeldVersionID != "" {
		t.Fatalf("result = %+v, want one plain agent save", result)
	}
	if len(f.recorder.records) != 1 || f.recorder.records[0].Origin != api.SourceChangeOriginAgent {
		t.Fatalf("ledger records = %+v, want the agent's save alone", f.recorder.records)
	}
}

func TestAgentSaveJournalRecordsOrigin(t *testing.T) {
	f := newAgentFixture(t, map[string]string{"a.txt": "base\n"})
	document := f.open(t, "a.txt")
	edit := agentEdit(document, "agent\n")
	_, err := f.service.ApplyAgentEdit(t.Context(), edit)
	testutil.FailErr(t, "apply", err)
	mutation, err := f.store.Mutation(t.Context(), edit.OperationID)
	testutil.FailErr(t, "mutation", err)
	if mutation.Origin != api.SourceChangeOriginAgent || mutation.ToolCallID != "call-1" || mutation.ToolName != "edit" || mutation.Status != "complete" {
		t.Fatalf("mutation = %+v", mutation)
	}
}

// A publication that fails after the document accepted the edit is a result
// the agent can act on: the person sees the text, the file does not hold it,
// and the retained state names it. It is never a refusal of the edit.
func TestAgentPublicationFailureIsAResultNotARefusal(t *testing.T) {
	f := newAgentFixture(t, map[string]string{"a.txt": "base\n"})
	document := f.open(t, "a.txt")
	testutil.FailErr(t, "make the root unwritable", os.Chmod(f.root, 0o555))
	t.Cleanup(func() { _ = os.Chmod(f.root, 0o755) })
	if err := os.WriteFile(filepath.Join(f.root, "probe.txt"), []byte("x"), 0o644); err == nil {
		t.Skip("this environment writes into unwritable directories")
	}

	edit := agentEdit(document, "agent\n")
	result, err := f.service.ApplyAgentEdit(t.Context(), edit)
	testutil.FailErr(t, "apply", err)
	if result.Saved || result.PublicationError == nil || result.HeldVersionID == "" {
		t.Fatalf("publication failure was not reported as a held result: %+v", result)
	}
	if result.Document.Draft != "agent\n" || !result.Document.Dirty || result.Document.HeldAgentVersionID != result.HeldVersionID {
		t.Fatalf("document did not keep the accepted edit: %+v", result.Document)
	}
	testutil.FailErr(t, "restore the root", os.Chmod(f.root, 0o755))
	if f.disk(t, "a.txt") != "base\n" {
		t.Fatalf("disk changed despite the failed publication: %q", f.disk(t, "a.txt"))
	}
	// Retrying the same operation resumes the receipt rather than applying twice.
	again, err := f.service.ApplyAgentEdit(t.Context(), edit)
	testutil.FailErr(t, "retry original operation", err)
	if again == nil || again.Saved || again.PublicationError == nil || again.HeldVersionID != result.HeldVersionID ||
		again.Document.Revision != result.Document.Revision || again.Document.Draft != "agent\n" {
		t.Fatalf("retry did not resume original held receipt: %+v (first=%+v)", again, result)
	}
	if f.disk(t, "a.txt") != "base\n" {
		t.Fatalf("retry unexpectedly published held edit to disk: %q", f.disk(t, "a.txt"))
	}
}

// Text typed before the save of a finished file is done joins that file: it has
// the file's encoding and line endings, unless the person chose others.
func TestTextTypedDuringASaveJoinsTheFileThatWasWritten(t *testing.T) {
	for name, tc := range map[string]struct{ written, chosen, want string }{
		"crlf":              {"ONE\r\ntwo\r\n", "", "ONE\r\ntwo\r\nmine\r\n"},
		"mixed":             {"ONE\r\ntwo\n", "", "ONE\r\ntwo\nmine\n"},
		"the person's crlf": {"ONE\ntwo\n", "crlf", "ONE\r\ntwo\r\nmine\r\n"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAgentFixture(t, map[string]string{"a.txt": "one\ntwo\n"})
			edit := agentEdit(f.open(t, "a.txt"), tc.written)
			edit.Encoding = textfile.UTF16LEBOM
			f.recorder.err = errors.New("held before the save is recorded")
			result, err := f.service.ApplyAgentEdit(t.Context(), edit)
			testutil.FailErr(t, "write the file", err)
			if result.PublicationError == nil {
				t.Fatal("the save was not held")
			}
			held := result.Document
			eol := held.EOL
			if tc.chosen != "" {
				eol = tc.chosen
			}
			_, err = f.service.ReplaceSnapshot(t.Context(), held.ID, f.project.ID, SnapshotReplacement{
				DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: held.Revision},
				Content:         "ONE\ntwo\nmine\n", EOL: eol, MixedEOL: held.MixedEOL})
			testutil.FailErr(t, "type", err)
			f.recorder.err = nil
			testutil.FailErr(t, "finish the save", f.service.Recover(t.Context()))
			typed, err := f.store.Get(t.Context(), held.ID)
			testutil.FailErr(t, "read the document", err)
			_, err = f.service.Save(t.Context(), f.project, typed.ID, "window", uuid.NewString(), "", 0, typed.Revision)
			testutil.FailErr(t, "save the typed text", err)
			if got, want := f.disk(t, "a.txt"), string(testutil.EncodeTextFixture(t, tc.want, textfile.UTF16LEBOM)); got != want {
				t.Fatalf("file holds %q, want %q", got, want)
			}
		})
	}
}

// A rewrite too large to align still reads, and saves, as a file.
func TestLargeRewriteOfMixedEndingsStaysReadable(t *testing.T) {
	var before, draft strings.Builder
	for i := range 700 {
		fmt.Fprintf(&before, "old %d\r\nkept\n", i)
		fmt.Fprintf(&draft, "kept\nnew %d\nkept\n", i)
	}
	f := newAgentFixture(t, map[string]string{"a.txt": before.String()})
	d := f.open(t, "a.txt")
	d, err := f.service.ReplaceSnapshot(t.Context(), d.ID, f.project.ID, SnapshotReplacement{
		DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: d.Revision},
		Content:         draft.String(), EOL: d.EOL, MixedEOL: d.MixedEOL})
	testutil.FailErr(t, "rewrite", err)
	file, err := f.service.DraftFile(t.Context(), f.project.ID, d.ID, d.Revision)
	testutil.FailErr(t, "read the rewrite", err)
	_, err = f.service.Save(t.Context(), f.project, d.ID, "window", uuid.NewString(), "", 0, d.Revision)
	testutil.FailErr(t, "save the rewrite", err)
	if f.disk(t, "a.txt") != string(file.Bytes) || strings.ReplaceAll(string(file.Bytes), "\r\n", "\n") != draft.String() {
		t.Fatal("the rewrite was read as another file than its save wrote")
	}
}

// The line endings of a mixed file are only in the file, so an earlier revision
// has no file of its own once a save replaced that one.
func TestRetainedRevisionHasNoOtherFileThanItsSaveWrote(t *testing.T) {
	for name, content := range map[string]string{"lf": "one\ntwo\n", "crlf": "one\r\ntwo\r\n", "mixed": "one\r\ntwo\n"} {
		t.Run(name, func(t *testing.T) {
			f := newAgentFixture(t, map[string]string{"a.txt": content})
			opened := f.open(t, "a.txt")
			d, err := f.service.ReplaceSnapshot(t.Context(), opened.ID, f.project.ID, SnapshotReplacement{
				DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: opened.Revision},
				Content:         "one\nTWO\n", EOL: opened.EOL, MixedEOL: opened.MixedEOL})
			testutil.FailErr(t, "type", err)
			_, err = f.service.Pin(t.Context(), f.project.ID, d.ID, d.Revision)
			testutil.FailErr(t, "retain", err)
			_, err = f.service.Save(t.Context(), f.project, d.ID, "window", uuid.NewString(), "", 0, d.Revision)
			testutil.FailErr(t, "save", err)
			file, err := f.service.DraftFile(t.Context(), f.project.ID, d.ID, d.Revision)
			if name == "mixed" {
				if !errors.Is(err, ErrRevisionConflict) {
					t.Fatalf("the revision before the save: %v", err)
				}
				return
			}
			testutil.FailErr(t, "the revision before the save", err)
			if string(file.Bytes) != f.disk(t, "a.txt") {
				t.Fatalf("read as %q", file.Bytes)
			}
		})
	}
}

// Unsaved text stays readable, with one line ending, whatever became of the
// file that held its mixed ones.
func TestUnsavedTextHasAFileWhenItsOwnIsGoneOrTooLarge(t *testing.T) {
	for name, replace := range map[string]func(path string) error{
		"gone":      os.Remove,
		"too large": func(path string) error { return os.Truncate(path, projectsource.SourceWriteMaxBytes+1) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newAgentFixture(t, map[string]string{"a.txt": "one\r\ntwo\nthree\r\n"})
			opened := f.open(t, "a.txt")
			_, err := f.service.ReplaceSnapshot(t.Context(), opened.ID, f.project.ID, SnapshotReplacement{
				DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: opened.Revision},
				Content:         "one\nTWO\nthree\n", EOL: opened.EOL, MixedEOL: opened.MixedEOL})
			testutil.FailErr(t, "type", err)
			testutil.FailErr(t, "replace the file", replace(filepath.Join(f.root, "a.txt")))
			testutil.FailErr(t, "observe the file", f.service.ObserveExternal(t.Context(), f.project, nil))
			file, err := f.service.DraftFile(t.Context(), f.project.ID, opened.ID, 0)
			testutil.FailErr(t, "read the text", err)
			if !(file.Document.Absent || file.Document.Diverged) || string(file.Bytes) != textfile.SerializeEOL("one\nTWO\nthree\n", opened.EOL) {
				t.Fatalf("read %q of %+v", file.Bytes, file.Document)
			}
		})
	}
}

// Text whose file was deleted lands as the file a command read, so a save, an
// edit and an append all recreate it from the same bytes.
func TestTextOfADeletedFileLandsAsItWasRead(t *testing.T) {
	const typed = "one\nTWO\nthree\n"
	for name, land := range map[string]func(f agentFixture, file *DraftFile) (want string, err error){
		"save": func(f agentFixture, file *DraftFile) (string, error) {
			_, err := f.service.Save(t.Context(), f.project, file.Document.ID, "window", uuid.NewString(), "", 0, file.Document.Revision)
			return string(file.Bytes), err
		},
		"edit": func(f agentFixture, file *DraftFile) (string, error) {
			_, err := f.service.ApplyAgentEdit(t.Context(), agentEdit(file.Document, typed+"four\n"))
			return string(file.Bytes) + textfile.SerializeEOL("four\n", file.Document.EOL), err
		},
		"back to the saved text": func(f agentFixture, file *DraftFile) (string, error) {
			result, err := f.service.ApplyAgentEdit(t.Context(), agentEdit(file.Document, "one\ntwo\nthree\n"))
			if err == nil && !result.Saved {
				err = errors.New("the text was not saved")
			}
			return textfile.SerializeEOL("one\ntwo\nthree\n", file.Document.EOL), err
		},
		"append": func(f agentFixture, file *DraftFile) (string, error) {
			edit := agentEdit(file.Document, string(file.Bytes)+"four\n")
			edit.Encoding = file.Document.Encoding
			if _, err := f.service.PreviewAgentEdits(t.Context(), []AgentEdit{edit}); err != nil {
				return "", err
			}
			_, err := f.service.ApplyAgentEdit(t.Context(), edit)
			return edit.Content, err
		},
	} {
		for _, replaced := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, replaced first %t", name, replaced), func(t *testing.T) {
				f := newAgentFixture(t, map[string]string{"a.txt": "one\r\ntwo\nthree\r\n"})
				opened := f.open(t, "a.txt")
				_, err := f.service.ReplaceSnapshot(t.Context(), opened.ID, f.project.ID, SnapshotReplacement{
					DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: opened.Revision},
					Content:         typed, EOL: opened.EOL, MixedEOL: opened.MixedEOL})
				testutil.FailErr(t, "type", err)
				if replaced {
					f.write(t, "a.txt", "binary\x00")
					testutil.FailErr(t, "observe the other file", f.service.ObserveExternal(t.Context(), f.project, nil))
				}
				testutil.FailErr(t, "delete the file", os.Remove(filepath.Join(f.root, "a.txt")))
				testutil.FailErr(t, "observe the file", f.service.ObserveExternal(t.Context(), f.project, nil))
				file, err := f.service.DraftFile(t.Context(), f.project.ID, opened.ID, 0)
				testutil.FailErr(t, "read the text", err)
				want, err := land(f, file)
				testutil.FailErr(t, "land the text", err)
				if got := f.disk(t, "a.txt"); got != want {
					t.Fatalf("landed %q, want %q", got, want)
				}
				saved := f.open(t, "a.txt")
				if saved.Dirty || saved.Absent {
					t.Fatalf("saved document = %+v", saved)
				}
			})
		}
	}
}
