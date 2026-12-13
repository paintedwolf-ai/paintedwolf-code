package toolhost

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

type fakeEditorDocuments struct {
	mu      sync.Mutex
	docs    map[string]tools.EditorDocumentText
	applied []tools.EditorDocumentEdit
}

func newFakeEditorDocuments() *fakeEditorDocuments {
	return &fakeEditorDocuments{docs: make(map[string]tools.EditorDocumentText)}
}

func (f *fakeEditorDocuments) key(rootID, relPath string) string {
	return rootID + ":" + filepath.ToSlash(relPath)
}

func (f *fakeEditorDocuments) put(rootID, relPath string, doc tools.EditorDocumentText) {
	f.mu.Lock()
	f.docs[f.key(rootID, relPath)] = doc
	f.mu.Unlock()
}

func (f *fakeEditorDocuments) get(rootID, relPath string) tools.EditorDocumentText {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.docs[f.key(rootID, relPath)]
}

func (f *fakeEditorDocuments) OpenDocument(_ context.Context, _ string, _ sourcebranch.ID, rootID, relPath string) (tools.EditorDocumentText, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	doc, ok := f.docs[f.key(rootID, relPath)]
	return doc, ok, nil
}

func (f *fakeEditorDocuments) PreviewAgentEdits(_ context.Context, _ string, _ []tools.EditorDocumentEdit) ([]tools.EditorDocumentPreview, error) {
	return nil, errors.New("unused in test")
}

func (f *fakeEditorDocuments) ApplyAgentEdit(_ context.Context, _ string, edit tools.EditorDocumentEdit) (tools.EditorDocumentApplyResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for k, doc := range f.docs {
		if doc.ID != edit.DocumentID {
			continue
		}
		if edit.ExpectedRevision != doc.Revision {
			return tools.EditorDocumentApplyResult{}, tools.ErrEditorExecutionConflict
		}
		doc.Text = edit.Content
		doc.Revision++
		doc.Dirty = true
		f.docs[k] = doc
		f.applied = append(f.applied, edit)
		return tools.EditorDocumentApplyResult{Document: doc, Saved: false}, nil
	}
	return tools.EditorDocumentApplyResult{}, tools.ErrEditorDocumentMoved
}

func (f *fakeEditorDocuments) appliedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.applied)
}

func TestCT11EditorDraftRoutingSyntaxHealthAndConflicts(t *testing.T) {
	const (
		cleanGo     = "package p\n\nfunc A() int {\n\treturn 1\n}\n\nfunc B() int {\n\treturn 2\n}\n"
		brokenTwo   = "package p\n\nfunc A( {\n\treturn 1\n}\n\nfunc B( {\n\treturn 2\n}\n"
		brokenOne   = "package p\n\nfunc A() int {\n\treturn 1\n}\n\nfunc B( {\n\treturn 2\n}\n"
		brokenOther = "package p\n\nfunc A( {\n\treturn 99\n}\n\nfunc B( {\n\treturn 2\n}\n"
	)

	newOverlay := func(t *testing.T, dir string, docs *fakeEditorDocuments, op string) (*pythondocuments.OverlayAdapter, tools.ToolContext) {
		t.Helper()
		tc := tools.ToolContext{
			Identity: tools.ToolIdentity{ProjectID: "proj-1", SessionID: "sess-1", ToolCallID: "call-1"},
			Source:   tools.ToolSource{Documents: docs},
			Effects:  tools.ToolEffects{Out: &tools.ToolInvocationOut{}},
		}
		roots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}}
		door := native.NewPythonMutationDoor(tc, roots).WithOperation(op)
		bridge := newEditorDocumentsBridge(tc, op)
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
		docs := newFakeEditorDocuments()
		docs.put("r1", "main.go", tools.EditorDocumentText{
			ID:         "doc-main",
			Revision:   3,
			Text:       brokenTwo,
			BaseSHA256: pythondocuments.SHA256Hex([]byte(cleanGo)),
			Dirty:      true,
		})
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
		if len(report.Published) != 1 || docs.appliedCount() != 1 {
			t.Fatalf("expected 1 editor publication, report=%+v applied=%d", report, docs.appliedCount())
		}
		if got := docs.get("r1", "main.go").Text; got != brokenOne {
			t.Fatalf("editor draft = %q, want %q", got, brokenOne)
		}
		if len(tc.Effects.Out.FileEdits) != 1 {
			t.Fatalf("expected 1 FileEdit, got %+v", tc.Effects.Out.FileEdits)
		}
	})

	t.Run("unsaved broken editor draft rejects non-improving repair without mutating draft", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "seed clean disk", os.WriteFile(filepath.Join(dir, "main.go"), []byte(cleanGo), 0o644))
		docs := newFakeEditorDocuments()
		docs.put("r1", "main.go", tools.EditorDocumentText{
			ID:         "doc-main",
			Revision:   3,
			Text:       brokenTwo,
			BaseSHA256: pythondocuments.SHA256Hex([]byte(cleanGo)),
			Dirty:      true,
		})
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
		if !errors.As(err, &reject) || reject.Code != "MUTATION_REPAIR_NOT_IMPROVED" {
			t.Fatalf("err = %v, want MUTATION_REPAIR_NOT_IMPROVED", err)
		}
		if reject.Data["tool"] != "python" || reject.Data["mutation_new_path"] != false {
			t.Fatalf("unexpected reject data: %+v", reject.Data)
		}
		if docs.appliedCount() != 0 || len(report.Published) != 0 || len(tc.Effects.Out.FileEdits) != 0 {
			t.Fatalf("rejected draft write mutated state: applied=%d report=%+v edits=%+v", docs.appliedCount(), report, tc.Effects.Out.FileEdits)
		}
		if got := docs.get("r1", "main.go").Text; got != brokenTwo {
			t.Fatalf("editor draft changed on reject: %q", got)
		}
	})

	t.Run("concurrent human edit in editor reports revision conflict instead of syntax error", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "seed clean disk", os.WriteFile(filepath.Join(dir, "main.go"), []byte(cleanGo), 0o644))
		docs := newFakeEditorDocuments()
		docs.put("r1", "main.go", tools.EditorDocumentText{
			ID:         "doc-main",
			Revision:   3,
			Text:       cleanGo,
			BaseSHA256: pythondocuments.SHA256Hex([]byte(cleanGo)),
			Dirty:      true,
		})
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
		docs.put("r1", "main.go", tools.EditorDocumentText{
			ID:         "doc-main",
			Revision:   4,
			Text:       strings.Replace(cleanGo, "return 1", "return 77", 1),
			BaseSHA256: pythondocuments.SHA256Hex([]byte(cleanGo)),
			Dirty:      true,
		})

		report, err := overlay.Settle(context.Background(), true)
		var conflictErr *pythondocuments.RevisionConflictError
		if !errors.As(err, &conflictErr) || len(report.Conflicts) != 1 {
			t.Fatalf("expected RevisionConflictError, got err=%v report=%+v", err, report)
		}
		if docs.appliedCount() != 0 {
			t.Fatalf("conflicting edit should not apply, applied=%d", docs.appliedCount())
		}
	})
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
		if reject == nil || reject.Code != "MUTATION_BROKE_PARSE" {
			t.Fatalf("expected MUTATION_BROKE_PARSE, got %v", syntaxReject)
		}

		resp := &portablepython.ToolResponse{
			ExecutionID:     "exec-partial-1",
			Backend:         pythonruntime.BackendWazeroCompiler,
			ExitCode:        0,
			CleanCompletion: false,
			Stop: &pythonruntime.TerminalStop{
				Code:   pythonruntime.StopCode(reject.Code),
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
		if direct.Code != "MUTATION_BROKE_PARSE" {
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
		if cmdReject.Code != "MUTATION_BROKE_PARSE" || cmdReject.Data["tool"] != "command" || cmdReject.Data["path"] != "second.go" || cmdReject.Data["prior_completed_effects"] != 1 {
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
				Code:   pythonruntime.StopRevisionConflict,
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
		if direct.Code != string(pythonruntime.StopRevisionConflict) {
			t.Fatalf("direct conflict code = %q, want %q", direct.Code, pythonruntime.StopRevisionConflict)
		}
		if direct.Data["path"] != "second.go" || direct.Data["prior_completed_effects"] != 1 || direct.Data["revision_change_observed"] != true {
			t.Fatalf("direct conflict facts lost partial/conflict info: %+v", direct.Data)
		}
	})

	t.Run("managed command pytest preserves partial effects and facts for syntax and conflict stops", func(t *testing.T) {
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
			Code: string(pythonruntime.StopRevisionConflict),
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
			wantCode string
		}{
			{"syntax_reject", syntaxStop, "MUTATION_BROKE_PARSE"},
			{"revision_conflict", conflictStop, string(pythonruntime.StopRevisionConflict)},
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
				if out.Refusal == nil || out.Refusal.Code != tc.wantCode {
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
	})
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
	t.Cleanup(func() { testutil.FailErr(t, "close portable Python service", svc.Close(t.Context())) })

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
		if directStop == nil || directStop.Code != "MUTATION_BROKE_PARSE" {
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
		if out.Refusal == nil || out.Refusal.Code != "MUTATION_BROKE_PARSE" {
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
