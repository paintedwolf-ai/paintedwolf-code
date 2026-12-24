package toolhost

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	ct11CleanGo     = "package p\n\nfunc A() int {\n\treturn 1\n}\n\nfunc B() int {\n\treturn 2\n}\n"
	ct11BrokenTwo   = "package p\n\nfunc A( {\n\treturn 1\n}\n\nfunc B( {\n\treturn 2\n}\n"
	ct11BrokenOne   = "package p\n\nfunc A() int {\n\treturn 1\n}\n\nfunc B( {\n\treturn 2\n}\n"
	ct11BrokenOther = "package p\n\nfunc A( {\n\treturn 99\n}\n\nfunc B( {\n\treturn 2\n}\n"
)

func TestCT11EditorDraftRoutingSyntaxHealthAndConflicts(t *testing.T) {
	const (
		cleanGo     = ct11CleanGo
		brokenTwo   = ct11BrokenTwo
		brokenOne   = ct11BrokenOne
		brokenOther = ct11BrokenOther
	)

	newOverlay := func(t *testing.T, dir string, docs *pythonEditorDocsStub, op string) (*pythondocuments.OverlayAdapter, tools.ToolContext) {
		t.Helper()
		tc := tools.ToolContext{
			Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: "sess-1", ToolCallID: "call-1"},
			Source: tools.InvocationSource{
				SourceWorkspaceKind: api.SourceWorkspaceKindProject,
				ActiveRootID:        "r1",
				Roots:               []projectroot.RootRef{{ID: "r1", Label: "workspace", Path: dir}},
				EditorDocuments:     docs,
			},
			Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		}
		roots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}}
		door := native.NewPythonMutationDoor(tc, roots).WithOperation(op)
		bridge := newEditorDocumentsBridgeForOperation(tc, op)
		store := pythondocuments.NewHostDocumentStore(roots, bridge, door)
		overlay := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
			ExecutionID: "exec-editor-ct11",
			Store:       store,
			Roots:       []pythondocuments.RootSpec{{ID: "r1", Label: "workspace", Default: true}},
		})
		return overlay, tc
	}

	t.Run("unsaved broken editor draft allows improving repair while disk is clean", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "seed clean disk", os.WriteFile(filepath.Join(dir, "main.go"), []byte(cleanGo), 0o644))
		docs := newPythonEditorDocsStub()
		docs.docs["r1/main.go"] = &tools.EditorDocumentText{
			ID:         "doc-main",
			Revision:   3,
			Text:       brokenTwo,
			BaseSHA256: pythondocuments.SHA256Hex([]byte(cleanGo)),
			Dirty:      true,
		}
		overlay, tc := newOverlay(t, dir, docs, "python")

		f, errno := overlay.Open(context.Background(), pythonruntime.OpenRequest{
			Path:  "main.go",
			Flags: pythonruntime.OpenRead | pythonruntime.OpenWrite | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open main.go: %v", errno)
		}
		_, _ = f.Write([]byte(brokenOne))
		_ = f.Close()

		report, err := overlay.Settle(context.Background(), true)
		testutil.FailErr(t, "improving repair against broken editor draft should succeed", err)
		if len(report.Published) != 1 || docs.applied != 1 {
			t.Fatalf("expected 1 editor publication, report=%+v applied=%d", report, docs.applied)
		}
		if got := docs.docs["r1/main.go"].Text; got != brokenOne {
			t.Fatalf("editor draft = %q, want %q", got, brokenOne)
		}
		if len(tc.Effects.Out.FileEdits) != 1 {
			t.Fatalf("expected 1 FileEdit, got %+v", tc.Effects.Out.FileEdits)
		}
	})

	t.Run("unsaved broken editor draft rejects non-improving repair without mutating draft", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "seed clean disk", os.WriteFile(filepath.Join(dir, "main.go"), []byte(cleanGo), 0o644))
		docs := newPythonEditorDocsStub()
		docs.docs["r1/main.go"] = &tools.EditorDocumentText{
			ID:         "doc-main",
			Revision:   3,
			Text:       brokenTwo,
			BaseSHA256: pythondocuments.SHA256Hex([]byte(cleanGo)),
			Dirty:      true,
		}
		overlay, tc := newOverlay(t, dir, docs, "python")

		f, errno := overlay.Open(context.Background(), pythonruntime.OpenRequest{
			Path:  "main.go",
			Flags: pythonruntime.OpenRead | pythonruntime.OpenWrite | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open main.go: %v", errno)
		}
		_, _ = f.Write([]byte(brokenOther))
		_ = f.Close()

		report, err := overlay.Settle(context.Background(), true)
		var reject *toolrejection.ToolReject
		if !errors.As(err, &reject) || reject.Code != policycode.MutationRepairNotImproved {
			t.Fatalf("err = %v, want MUTATION_REPAIR_NOT_IMPROVED", err)
		}
		if reject.Data["tool"] != "python" || reject.Data["mutation_new_path"] != false {
			t.Fatalf("unexpected reject data: %+v", reject.Data)
		}
		if docs.applied != 0 || len(report.Published) != 0 || len(tc.Effects.Out.FileEdits) != 0 {
			t.Fatalf("rejected draft write mutated state: applied=%d report=%+v edits=%+v", docs.applied, report, tc.Effects.Out.FileEdits)
		}
		if got := docs.docs["r1/main.go"].Text; got != brokenTwo {
			t.Fatalf("editor draft changed on reject: %q", got)
		}
	})

	t.Run("concurrent human edit in editor reports revision conflict instead of syntax error", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "seed clean disk", os.WriteFile(filepath.Join(dir, "main.go"), []byte(cleanGo), 0o644))
		docs := newPythonEditorDocsStub()
		docs.docs["r1/main.go"] = &tools.EditorDocumentText{
			ID:         "doc-main",
			Revision:   3,
			Text:       cleanGo,
			BaseSHA256: pythondocuments.SHA256Hex([]byte(cleanGo)),
			Dirty:      true,
		}
		overlay, _ := newOverlay(t, dir, docs, "command")

		f, errno := overlay.Open(context.Background(), pythonruntime.OpenRequest{
			Path:  "main.go",
			Flags: pythonruntime.OpenRead | pythonruntime.OpenWrite | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open main.go: %v", errno)
		}
		_, _ = f.Write([]byte(brokenTwo))
		_ = f.Close()

		// Simulate concurrent human edit advancing editor revision before Settle.
		docs.docs["r1/main.go"] = &tools.EditorDocumentText{
			ID:         "doc-main",
			Revision:   4,
			Text:       strings.Replace(cleanGo, "return 1", "return 77", 1),
			BaseSHA256: pythondocuments.SHA256Hex([]byte(cleanGo)),
			Dirty:      true,
		}

		report, err := overlay.Settle(context.Background(), true)
		var conflictErr *pythondocuments.RevisionConflictError
		if !errors.As(err, &conflictErr) || len(report.Conflicts) != 1 {
			t.Fatalf("expected RevisionConflictError, got err=%v report=%+v", err, report)
		}
		if docs.applied != 0 {
			t.Fatalf("conflicting edit should not apply, applied=%d", docs.applied)
		}
	})
}

func TestCT11RebaseCapableEditorBlocksDisjointHumanEdits(t *testing.T) {
	const (
		cleanGo   = ct11CleanGo
		brokenTwo = ct11BrokenTwo
	)
	humanEdited := strings.Replace(cleanGo, "return 2", "return 202", 1)

	t.Run("disjoint human edit before validation", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "seed clean disk", os.WriteFile(filepath.Join(dir, "main.go"), []byte(cleanGo), 0o644))
		docs := newRebaseCapableEditorStub()
		docs.docs["r1/main.go"] = &tools.EditorDocumentText{
			ID:         "doc-main",
			Revision:   3,
			Text:       cleanGo,
			BaseSHA256: pythondocuments.SHA256Hex([]byte(cleanGo)),
			Dirty:      false,
		}
		overlay, tc, _ := newRebaseOverlay(t, dir, docs, "python")

		f, errno := overlay.Open(context.Background(), pythonruntime.OpenRequest{
			Path:  "main.go",
			Flags: pythonruntime.OpenRead | pythonruntime.OpenWrite | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open main.go: %v", errno)
		}
		_, _ = f.Write([]byte(brokenTwo))
		_ = f.Close()

		// Disjoint human edit arrives before validation (rev 3 -> 4).
		docs.docs["r1/main.go"].Revision = 4
		docs.docs["r1/main.go"].Text = humanEdited
		docs.docs["r1/main.go"].Dirty = true

		report, err := overlay.Settle(context.Background(), true)
		var conflictErr *pythondocuments.RevisionConflictError
		if !errors.As(err, &conflictErr) || len(report.Conflicts) != 1 {
			t.Fatalf("expected RevisionConflictError, got err=%v report=%+v", err, report)
		}
		if docs.applied != 0 || len(report.Published) != 0 || len(tc.Effects.Out.FileEdits) != 0 {
			t.Fatalf("stale draft must not publish: applied=%d report=%+v edits=%+v", docs.applied, report, tc.Effects.Out.FileEdits)
		}
		if got := docs.docs["r1/main.go"].Text; got != humanEdited {
			t.Fatalf("human edit lost: got %q want %q", got, humanEdited)
		}
	})

	t.Run("disjoint human edit between validation and commit", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "seed clean disk", os.WriteFile(filepath.Join(dir, "main.go"), []byte(cleanGo), 0o644))
		docs := newRebaseCapableEditorStub()
		docs.docs["r1/main.go"] = &tools.EditorDocumentText{
			ID:         "doc-main",
			Revision:   3,
			Text:       cleanGo,
			BaseSHA256: pythondocuments.SHA256Hex([]byte(cleanGo)),
			Dirty:      false,
		}
		overlay, tc, bridge := newRebaseOverlay(t, dir, docs, "python")

		// Inject a disjoint human edit right after syntax validation and before ApplyAgentEdit.
		bridge.beforeApply = func() {
			docs.mu.Lock()
			docs.docs["r1/main.go"].Revision = 4
			docs.docs["r1/main.go"].Text = humanEdited
			docs.docs["r1/main.go"].Dirty = true
			docs.mu.Unlock()
		}

		f, errno := overlay.Open(context.Background(), pythonruntime.OpenRequest{
			Path:  "main.go",
			Flags: pythonruntime.OpenRead | pythonruntime.OpenWrite | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open main.go: %v", errno)
		}
		_, _ = f.Write([]byte(strings.Replace(cleanGo, "return 1", "return 101", 1)))
		_ = f.Close()

		report, err := overlay.Settle(context.Background(), true)
		var conflictErr *pythondocuments.RevisionConflictError
		if !errors.As(err, &conflictErr) || len(report.Conflicts) != 1 {
			t.Fatalf("expected RevisionConflictError when human edited between validation and commit, got err=%v report=%+v", err, report)
		}
		if docs.applied != 0 || len(report.Published) != 0 || len(tc.Effects.Out.FileEdits) != 0 {
			t.Fatalf("raced draft must not publish: applied=%d report=%+v edits=%+v", docs.applied, report, tc.Effects.Out.FileEdits)
		}
		if got := docs.docs["r1/main.go"].Text; got != humanEdited {
			t.Fatalf("human edit lost: got %q want %q", got, humanEdited)
		}
	})
}

func TestCT11RebaseCapableEditorReplacedDocumentIDAndAbsentDraft(t *testing.T) {
	const (
		cleanGo     = ct11CleanGo
		brokenTwo   = ct11BrokenTwo
		brokenOne   = ct11BrokenOne
		brokenOther = ct11BrokenOther
	)
	humanEdited := strings.Replace(cleanGo, "return 2", "return 202", 1)

	t.Run("same revision number with replaced DocumentID", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "seed clean disk", os.WriteFile(filepath.Join(dir, "main.go"), []byte(cleanGo), 0o644))
		docs := newRebaseCapableEditorStub()
		docs.docs["r1/main.go"] = &tools.EditorDocumentText{
			ID:         "doc-old",
			Revision:   3,
			Text:       cleanGo,
			BaseSHA256: pythondocuments.SHA256Hex([]byte(cleanGo)),
			Dirty:      false,
		}
		overlay, tc, _ := newRebaseOverlay(t, dir, docs, "python")

		f, errno := overlay.Open(context.Background(), pythonruntime.OpenRequest{
			Path:  "main.go",
			Flags: pythonruntime.OpenRead | pythonruntime.OpenWrite | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open main.go: %v", errno)
		}
		_, _ = f.Write([]byte(brokenTwo))
		_ = f.Close()

		// Replace DocumentID while keeping the exact same revision number (3).
		docs.docs["r1/main.go"] = &tools.EditorDocumentText{
			ID:         "doc-new",
			Revision:   3,
			Text:       humanEdited,
			BaseSHA256: pythondocuments.SHA256Hex([]byte(cleanGo)),
			Dirty:      false,
		}

		report, err := overlay.Settle(context.Background(), true)
		var conflictErr *pythondocuments.RevisionConflictError
		if !errors.As(err, &conflictErr) || len(report.Conflicts) != 1 {
			t.Fatalf("expected RevisionConflictError for replaced DocumentID, got err=%v report=%+v", err, report)
		}
		if docs.applied != 0 || len(report.Published) != 0 || len(tc.Effects.Out.FileEdits) != 0 {
			t.Fatalf("replaced doc must not publish: applied=%d report=%+v edits=%+v", docs.applied, report, tc.Effects.Out.FileEdits)
		}
		if got := docs.docs["r1/main.go"].Text; got != humanEdited {
			t.Fatalf("new document text lost: got %q want %q", got, humanEdited)
		}
	})

	t.Run("improving and non-improving edits on unsaved draft absent on disk", func(t *testing.T) {
		// Subcase A: Improving repair on dirty unsaved draft absent on disk succeeds.
		dir := t.TempDir()
		docs := newRebaseCapableEditorStub()
		docs.docs["r1/unsaved.go"] = &tools.EditorDocumentText{
			ID:       "doc-unsaved",
			Revision: 2,
			Text:     brokenTwo,
			Dirty:    true,
			Absent:   true,
		}
		overlay, tc, _ := newRebaseOverlay(t, dir, docs, "python")

		f, errno := overlay.Open(context.Background(), pythonruntime.OpenRequest{
			Path:  "unsaved.go",
			Flags: pythonruntime.OpenRead | pythonruntime.OpenWrite | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open unsaved.go: %v", errno)
		}
		_, _ = f.Write([]byte(brokenOne))
		_ = f.Close()

		report, err := overlay.Settle(context.Background(), true)
		testutil.FailErr(t, "improving repair on unsaved absent-on-disk draft should succeed", err)
		if docs.applied != 1 || len(report.Published) != 1 || len(tc.Effects.Out.FileEdits) != 1 {
			t.Fatalf("expected 1 applied edit: applied=%d report=%+v edits=%+v", docs.applied, report, tc.Effects.Out.FileEdits)
		}
		if got := docs.docs["r1/unsaved.go"].Text; got != brokenOne {
			t.Fatalf("unsaved draft = %q, want %q", got, brokenOne)
		}

		// Subcase B: Non-improving repair on dirty unsaved draft absent on disk
		// rejects with MUTATION_REPAIR_NOT_IMPROVED and mutation_new_path=false.
		docs2 := newRebaseCapableEditorStub()
		docs2.docs["r1/unsaved.go"] = &tools.EditorDocumentText{
			ID:       "doc-unsaved-2",
			Revision: 2,
			Text:     brokenTwo,
			Dirty:    true,
			Absent:   true,
		}
		overlay2, tc2, _ := newRebaseOverlay(t, dir, docs2, "python")

		f2, errno := overlay2.Open(context.Background(), pythonruntime.OpenRequest{
			Path:  "unsaved.go",
			Flags: pythonruntime.OpenRead | pythonruntime.OpenWrite | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("open unsaved.go (2): %v", errno)
		}
		_, _ = f2.Write([]byte(brokenOther))
		_ = f2.Close()

		report2, err2 := overlay2.Settle(context.Background(), true)
		var reject *toolrejection.ToolReject
		if !errors.As(err2, &reject) || reject.Code != policycode.MutationRepairNotImproved {
			t.Fatalf("err = %v, want MUTATION_REPAIR_NOT_IMPROVED", err2)
		}
		if reject.Data["mutation_new_path"] != false {
			t.Fatalf("unsaved draft with prior text misclassified as new: %+v", reject.Data)
		}
		if docs2.applied != 0 || len(report2.Published) != 0 || len(tc2.Effects.Out.FileEdits) != 0 {
			t.Fatalf("rejected repair mutated state: applied=%d report=%+v edits=%+v", docs2.applied, report2, tc2.Effects.Out.FileEdits)
		}
		if got := docs2.docs["r1/unsaved.go"].Text; got != brokenTwo {
			t.Fatalf("unsaved draft changed on reject: %q", got)
		}
	})
}

// rebaseCapableEditorStub models editordoc's real execution_pin.go + agent_batch.go
// semantics: Pin.Revision <= doc.Revision is admitted and rebased unless
// ReviewedRevision != 0 && ReviewedRevision != doc.Revision (which returns
// ErrEditorDocumentMoved, matching editordoc.ErrRevisionConflict).
type rebaseCapableEditorStub struct {
	*pythonEditorDocsStub
}

func newRebaseCapableEditorStub() *rebaseCapableEditorStub {
	return &rebaseCapableEditorStub{pythonEditorDocsStub: newPythonEditorDocsStub()}
}

func (s *rebaseCapableEditorStub) ApplyAgentEdit(_ context.Context, _ string, edit tools.EditorDocumentEdit) (tools.EditorDocumentApplied, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, doc := range s.docs {
		if doc.ID != edit.DocumentID {
			continue
		}
		if edit.Pin != nil && doc.Revision < edit.Pin.Revision {
			return tools.EditorDocumentApplied{}, tools.ErrEditorExecutionConflict
		}
		if edit.ReviewedRevision != 0 && edit.ReviewedRevision != doc.Revision {
			return tools.EditorDocumentApplied{}, tools.ErrEditorDocumentMoved
		}
		// Without ReviewedRevision matching, rebase-capable editordoc would
		// merge/apply onto the newer revision.
		doc.Revision++
		doc.Text = edit.Content
		doc.Dirty = !s.saved
		s.applied++
		return tools.EditorDocumentApplied{Document: *doc, Saved: s.saved}, nil
	}
	return tools.EditorDocumentApplied{}, tools.ErrEditorDocumentMoved
}

func newRebaseOverlay(t *testing.T, dir string, docs *rebaseCapableEditorStub, op string) (*pythondocuments.OverlayAdapter, tools.ToolContext, *editorDocumentsBridge) {
	t.Helper()
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: "sess-1", ToolCallID: "call-1"},
		Source: tools.InvocationSource{
			SourceWorkspaceKind: api.SourceWorkspaceKindProject,
			ActiveRootID:        "r1",
			Roots:               []projectroot.RootRef{{ID: "r1", Label: "workspace", Path: dir}},
			EditorDocuments:     docs,
		},
		Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}
	roots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}}
	door := native.NewPythonMutationDoor(tc, roots).WithOperation(op)
	bridge := newEditorDocumentsBridgeForOperation(tc, op).(*editorDocumentsBridge)
	store := pythondocuments.NewHostDocumentStore(roots, bridge, door)
	overlay := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
		ExecutionID: "exec-editor-rebase-ct11",
		Store:       store,
		Roots:       []pythondocuments.RootSpec{{ID: "r1", Label: "workspace", Default: true}},
	})
	return overlay, tc, bridge
}

func TestCT11StopPathPreservesPartialEffectsAndFactsForDirectAndCommand(t *testing.T) {
	t.Run("earlier committed file plus syntax rejection preserves facts across direct and command projections", func(t *testing.T) {
		syntaxReject := native.ValidateSourcePublicationSyntax(
			context.Background(),
			"python",
			"second.go",
			false,
			[]byte("package p\nfunc A() int { return 1 }\n"),
			true,
			[]byte("package p\nfunc A( { return 1 }\n"),
		)
		reject := toolrejection.AsToolReject(syntaxReject)
		if reject == nil || reject.Code != policycode.MutationBrokeParse {
			t.Fatalf("expected MUTATION_BROKE_PARSE, got %v", syntaxReject)
		}

		resp := &portablepython.ToolResponse{
			ExecutionID:     "exec-partial-1",
			Backend:         pythonruntime.BackendWazeroCompiler,
			ExitCode:        0,
			CleanCompletion: false,
			Stop: &pythonruntime.TerminalStop{
				Code:   reject.Code,
				Reason: reject.Error(),
			},
			Settlement: &pythonruntime.SettlementReport{
				CleanCompletion: false,
				Published: []pythonruntime.PublishedChange{
					{
						Target:            pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "first.go"},
						Operation:         "write",
						BaseRevision:      "rev=disk:old",
						CommittedRevision: "rev=disk:new",
						BytesWritten:      40,
					},
				},
				PartialFailure:      reject,
				PartialFailureError: reject.Error(),
			},
		}

		direct := pythonTerminalRejectionForTurn(resp, tools.ToolContext{})
		if direct.Code != policycode.MutationBrokeParse {
			t.Fatalf("direct code = %q, want MUTATION_BROKE_PARSE", direct.Code)
		}
		if direct.Data["tool"] != "python" || direct.Data["path"] != "second.go" || direct.Data["prior_completed_effects"] != 1 {
			t.Fatalf("direct facts lost partial/identity info: %+v", direct.Data)
		}
		if direct.Data["syntax_transition"] != string(syntaxhealth.TransitionBrokeClean) || direct.Data["syntax_diagnostic"] == nil {
			t.Fatalf("direct facts lost syntax diagnostics: %+v", direct.Data)
		}

		cmdRejectSource := native.ValidateSourcePublicationSyntax(
			context.Background(),
			"command",
			"second.go",
			false,
			[]byte("package p\nfunc A() int { return 1 }\n"),
			true,
			[]byte("package p\nfunc A( { return 1 }\n"),
		)
		cmdReject := cloneSettlementRejectForCommand(resp, toolrejection.AsToolReject(cmdRejectSource))
		if cmdReject.Code != policycode.MutationBrokeParse || cmdReject.Data["tool"] != "command" || cmdReject.Data["path"] != "second.go" || cmdReject.Data["prior_completed_effects"] != 1 {
			t.Fatalf("command settlement reject lost facts: %+v", cmdReject)
		}
		if cmdReject.Data["syntax_diagnostic"] == nil || cmdReject.Data["parse_error"] == "" {
			t.Fatalf("command settlement reject lost diagnostics: %+v", cmdReject.Data)
		}
	})

	t.Run("earlier committed file plus non-syntax revision conflict preserves partial effects and conflict facts", func(t *testing.T) {
		conflict := pythonruntime.RevisionConflict{
			Target:           pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "second.go"},
			ExpectedRevision: "rev=disk:expected",
			ActualRevision:   "rev=disk:actual",
		}
		resp := &portablepython.ToolResponse{
			ExecutionID:     "exec-conflict-1",
			Backend:         pythonruntime.BackendWazeroCompiler,
			ExitCode:        0,
			CleanCompletion: false,
			Stop: &pythonruntime.TerminalStop{
				Code:   policycode.CommandRevisionConflict,
				Reason: "workspace settlement detected 1 revision conflict(s)",
			},
			Settlement: &pythonruntime.SettlementReport{
				CleanCompletion: false,
				Published: []pythonruntime.PublishedChange{
					{
						Target:            pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "first.go"},
						Operation:         "write",
						BaseRevision:      "rev=disk:old",
						CommittedRevision: "rev=disk:new",
						BytesWritten:      40,
					},
				},
				Conflicts:           []pythonruntime.RevisionConflict{conflict},
				PartialFailure:      &pythondocuments.RevisionConflictError{Conflict: conflict},
				PartialFailureError: (&pythondocuments.RevisionConflictError{Conflict: conflict}).Error(),
			},
		}

		direct := pythonTerminalRejectionForTurn(resp, tools.ToolContext{})
		if direct.Code != policycode.CommandRevisionConflict {
			t.Fatalf("direct conflict code = %q, want %q", direct.Code, policycode.CommandRevisionConflict)
		}
		if direct.Data["path"] != "second.go" || direct.Data["prior_completed_effects"] != 1 || direct.Data["revision_change_observed"] != true {
			t.Fatalf("direct conflict facts lost partial/conflict info: %+v", direct.Data)
		}
	})
}

func TestCT11ManagedCommandPytestPreservesPartialEffectsForSyntaxAndConflict(t *testing.T) {
	syntaxReject := toolrejection.AsToolReject(native.ValidateSourcePublicationSyntax(
		context.Background(),
		"command",
		"second.go",
		false,
		[]byte("package p\nfunc A() int { return 1 }\n"),
		true,
		[]byte("package p\nfunc A( { return 1 }\n"),
	))
	syntaxStop := cloneSettlementRejectForCommand(&portablepython.ToolResponse{
		Settlement: &pythonruntime.SettlementReport{
			Published: []pythonruntime.PublishedChange{{Target: pythonruntime.CanonicalTarget{RelPath: "first.go"}}},
		},
	}, syntaxReject)
	conflictStop := &toolrejection.ToolReject{
		Code: policycode.CommandRevisionConflict,
		Data: map[string]any{
			"tool":                     "command",
			"python_guest":             true,
			"stopped_operation":        "workspace publication",
			"path":                     "second.go",
			"expected_revision":        "rev=disk:expected",
			"observed_revision":        "rev=disk:actual",
			"revision_change_observed": true,
			"prior_completed_effects":  1,
		},
	}

	for _, tc := range []struct {
		name     string
		stop     *toolrejection.ToolReject
		wantCode policycode.Code
	}{
		{"syntax_reject", syntaxStop, policycode.MutationBrokeParse},
		{"revision_conflict", conflictStop, policycode.CommandRevisionConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := programtest.New(t, programtest.Options{})
			f.Runtime.PortablePython = staticPythonRunner{resp: command.PythonExecutionResponse{
				ExitCode:   0,
				StopCode:   tc.stop.Code,
				StopMsg:    tc.stop.Error(),
				StopReject: tc.stop,
			}}
			raw, err := f.Call(t, t.Context(), "pytest -q")
			testutil.FailErr(t, "invoke managed pytest", err)
			var out command.ProgramOutcome
			testutil.FailErr(t, "decode ProgramOutcome", json.Unmarshal([]byte(raw), &out))
			if out.Refusal == nil || out.Refusal.Code != tc.wantCode.String() {
				t.Fatalf("refusal = %+v, want %q", out.Refusal, tc.wantCode)
			}
			if out.Refusal.Details["tool"] != "command" || out.Refusal.Details["path"] != "second.go" {
				t.Fatalf("refusal lost operation identity/path: %+v", out.Refusal.Details)
			}
			if got, ok := out.Refusal.Details["prior_completed_effects"].(float64); !ok || got != 1 {
				t.Fatalf("prior_completed_effects = %#v, want 1", out.Refusal.Details["prior_completed_effects"])
			}
		})
	}
}

type staticPythonRunner struct {
	resp command.PythonExecutionResponse
	err  error
}

func (r staticPythonRunner) ExecuteCommand(_ context.Context, _ command.PythonExecutionRequest) (command.PythonExecutionResponse, error) {
	return r.resp, r.err
}

// TestCT11LiveDirectAndCommandPythonSyntaxHealth exercises real WASI Portable
// Python through both direct `python` and embedded `pytest` inside `command`
// when the staged Portable Python image is available.
func TestCT11LiveDirectAndCommandPythonSyntaxHealth(t *testing.T) {
	imageDir, err := portablepython.DiscoverImageDir()
	if err != nil {
		if os.Getenv("PW_REQUIRE_NATIVE_QUAL") == "1" {
			testutil.FailErr(t, "discover portable Python image", err)
		}
		t.Skipf("portable Python image unavailable: %v", err)
	}
	cfg := portablepython.ServiceConfig{
		ImageDir:    imageDir,
		ScratchRoot: t.TempDir(),
	}
	if strings.TrimSpace(os.Getenv(pythonruntime.EnvEngineDir)) == "" {
		cfg.Backend = pythonruntime.BackendWazeroCompiler
	}
	svc, err := portablepython.NewService(t.Context(), cfg)
	testutil.FailErr(t, "open portable Python service", err)
	t.Cleanup(func() {
		testutil.FailErr(t, "close portable Python service", svc.Close(context.WithoutCancel(t.Context())))
	})

	const cleanGo = "package p\n\nfunc Ok() int {\n\treturn 1\n}\n"

	t.Run("direct python partial settlement order preserves earlier commit and rejects broken file", func(t *testing.T) {
		var directStop *toolrejection.ToolReject
		f := programtest.New(t, programtest.Options{Context: func(_ string, tc *tools.ToolContext) {
			tc.Effects.Out = &tools.ToolInvocationOut{}
			tc.Effects.ReportTerminalStop = func(stop *toolrejection.ToolReject) { directStop = stop }
		}})
		runner := &portablePythonRunner{service: svc, boundary: f.Boundary}
		code := `
with open("first.go", "w") as f:
    f.write("package p\n\nfunc Ok() int {\n\treturn 1\n}\n")
with open("second.go", "w") as f:
    f.write("package p\n\nfunc Broken( {\n\treturn 1\n}\n")
with open("third.go", "w") as f:
    f.write("package p\n\nfunc Third() int {\n\treturn 3\n}\n")
`
		raw, err := f.Invoke(t, t.Context(), "python", map[string]any{"code": code}, runner.Run)
		testutil.FailErr(t, "invoke direct Python", err)
		if directStop == nil || directStop.Code != policycode.MutationBrokeParse {
			t.Fatalf("direct stop = %+v, want MUTATION_BROKE_PARSE", directStop)
		}
		if directStop.Data["tool"] != "python" || directStop.Data["path"] != "second.go" || directStop.Data["prior_completed_effects"] != 1 {
			t.Fatalf("direct stop facts = %+v", directStop.Data)
		}
		if directStop.Data["mutation_new_path"] != true || directStop.Data["syntax_diagnostic"] == nil {
			t.Fatalf("direct stop missing diagnostic/new-path facts: %+v", directStop.Data)
		}
		var resp portablepython.ToolResponse
		testutil.FailErr(t, "decode ToolResponse", json.Unmarshal([]byte(raw), &resp))
		if resp.Settlement == nil || len(resp.Settlement.Published) != 1 || resp.Settlement.Published[0].Target.RelPath != "first.go" {
			t.Fatalf("unexpected ToolResponse settlement: %+v", resp.Settlement)
		}
		gotFirst, err := os.ReadFile(filepath.Join(f.Dir, "first.go"))
		testutil.FailErr(t, "read first.go", err)
		if string(gotFirst) != cleanGo {
			t.Fatalf("first.go = %q, want %q", gotFirst, cleanGo)
		}
		if _, err := os.Stat(filepath.Join(f.Dir, "second.go")); !os.IsNotExist(err) {
			t.Fatalf("second.go must not commit: %v", err)
		}
		if _, err := os.Stat(filepath.Join(f.Dir, "third.go")); !os.IsNotExist(err) {
			t.Fatalf("third.go must not be attempted: %v", err)
		}
	})

	t.Run("embedded python inside command preserves operation identity partial effects and diagnostics", func(t *testing.T) {
		f := programtest.New(t, programtest.Options{})
		runner := &portablePythonRunner{service: svc, boundary: f.Boundary}
		f.Runtime.PortablePython = runner
		testPy := `
def test_partial_write():
    with open("first.go", "w") as f:
        f.write("package p\n\nfunc Ok() int {\n\treturn 1\n}\n")
    with open("second.go", "w") as f:
        f.write("package p\n\nfunc Broken( {\n\treturn 1\n}\n")
    with open("third.go", "w") as f:
        f.write("package p\n\nfunc Third() int {\n\treturn 3\n}\n")
`
		testutil.FailErr(t, "seed test_ct11.py", os.WriteFile(filepath.Join(f.Dir, "test_ct11.py"), []byte(testPy), 0o600))
		raw, err := f.Call(t, t.Context(), "pytest -q test_ct11.py")
		testutil.FailErr(t, "invoke managed pytest", err)
		var out command.ProgramOutcome
		testutil.FailErr(t, "decode ProgramOutcome", json.Unmarshal([]byte(raw), &out))
		if out.Refusal == nil || out.Refusal.Code != policycode.MutationBrokeParse.String() {
			t.Fatalf("managed pytest refusal = %+v, want MUTATION_BROKE_PARSE", out.Refusal)
		}
		if out.Refusal.Details["tool"] != "command" || out.Refusal.Details["path"] != "second.go" {
			t.Fatalf("managed pytest refusal lost operation identity/path: %+v", out.Refusal.Details)
		}
		if out.Refusal.Details["syntax_diagnostic"] == nil || out.Refusal.Details["mutation_new_path"] != true {
			t.Fatalf("managed pytest refusal lost diagnostics: %+v", out.Refusal.Details)
		}
		if gotFirst, err := os.ReadFile(filepath.Join(f.Dir, "first.go")); err != nil || string(gotFirst) != cleanGo {
			t.Fatalf("first.go should stay published: err=%v got=%q", err, gotFirst)
		}
		if _, err := os.Stat(filepath.Join(f.Dir, "second.go")); !os.IsNotExist(err) {
			t.Fatalf("second.go must not commit: %v", err)
		}
		if _, err := os.Stat(filepath.Join(f.Dir, "third.go")); !os.IsNotExist(err) {
			t.Fatalf("third.go must not be attempted: %v", err)
		}
	})
}
