package command

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"mvdan.cc/sh/v3/syntax"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/credentialstore/credentialstoretest"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/objective"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestProgramReceiptReportsWeakestChildEffectCertainty(t *testing.T) {
	nonzero := []ProgramExecutionOutcome{
		{EffectCertainty: string(toolcontract.EffectNone)},
		{EffectCertainty: string(toolcontract.EffectCompleted)},
		{EffectCertainty: string(toolcontract.EffectAttempted)},
	}
	for _, tc := range []struct {
		name    string
		outcome ProgramOutcome
		want    toolcontract.EffectCertainty
	}{
		{"attempt despite earlier exit", ProgramOutcome{NonzeroExecutions: nonzero}, toolcontract.EffectAttempted},
		{"uncertain counter outranks child receipts", ProgramOutcome{NonzeroExecutions: nonzero, UncertainEffects: 1}, toolcontract.EffectUnknown},
		{"completed despite an unrelated no-effect exit", ProgramOutcome{NonzeroExecutions: nonzero[:1], CompletedEffects: 1}, toolcontract.EffectCompleted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := programReceiptCertainty(tc.outcome); got != tc.want {
				t.Fatalf("receipt certainty %q, want %q", got, tc.want)
			}
		})
	}
}

// An admission refusal can prove only its own lack of effects. Pipelines
// may settle either stage first and report child receipts in either order.
func TestProgramReceiptPreservesSiblingEffectsAcrossRefusal(t *testing.T) {
	refusal := ProgramExecutionOutcome{State: "rejected", EffectCertainty: string(toolcontract.EffectNone)}
	for _, want := range []toolcontract.EffectCertainty{toolcontract.EffectUnknown, toolcontract.EffectAttempted, toolcontract.EffectCompleted, toolcontract.EffectNone} {
		sibling := ProgramExecutionOutcome{OwnerStarted: true, OwnerInvoked: true, EffectCertainty: string(want)}
		for _, order := range [][]ProgramExecutionOutcome{{refusal, sibling}, {sibling, refusal}} {
			if got := programReceiptCertainty(ProgramOutcome{NonzeroExecutions: order}); got != want {
				t.Errorf("receipt %q, want sibling %q in %+v", got, want, order)
			}
		}
	}
}

func TestStaticFeedbackWordAndAnnotateOtherResolvingReferences(t *testing.T) {
	t.Parallel()

	const ref = "{{paintedwolf-secret:01234567-89ab-4cde-8f01-23456789abcd}}"
	if _, ok := staticFeedbackWord(nil); ok {
		t.Fatal("nil word must not be static")
	}
	parseFirstWord := func(src string) *syntax.Word {
		f, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(src), "")
		testutil.FailErr(t, "parse "+src, err)
		return f.Stmts[0].Cmd.(*syntax.CallExpr).Args[0]
	}
	if got, ok := staticFeedbackWord(parseFirstWord(`'single'`)); !ok || got != "single" {
		t.Fatalf("single quoted = (%q, %v)", got, ok)
	}
	if got, ok := staticFeedbackWord(parseFirstWord(`"double"`)); !ok || got != "double" {
		t.Fatalf("double quoted = (%q, %v)", got, ok)
	}
	if _, ok := staticFeedbackWord(parseFirstWord(`"dyn-$X"`)); ok {
		t.Fatal("double quoted with expansion must not be static")
	}
	if _, ok := staticFeedbackWord(parseFirstWord(`$(echo hi)`)); ok {
		t.Fatal("command substitution must not be static")
	}

	catalog := map[string]toolcontract.CommandSpecification{
		"curl":  {Name: "curl", Forms: []toolcontract.OptionForm{{Spellings: []string{"-H"}, Arity: 1, ValueRole: "header"}}},
		"store": {Name: "store", Forms: []toolcontract.OptionForm{{Spellings: []string{"-i"}, ValueRole: "none"}}},
	}
	natives := map[string]NativeOperation{"store": {WritesReference: func(_ context.Context, bound commandprogram.BoundArgv, _ commandprogram.Fields) bool {
		return len(bound.Options("-i")) > 0
	}}}

	cases := []struct {
		name     string
		source   string
		span     toolcontract.SourceSpan
		wantMark bool
	}{
		{"external_prefix_assignment", "echo " + ref + "\nTOKEN='" + ref + "' ./run", toolcontract.SourceSpan{StartByte: 0, EndByte: len("echo " + ref)}, true},
		{"catalog_curl_header", "echo " + ref + "\ncurl -H 'Authorization: Bearer " + ref + "'", toolcontract.SourceSpan{StartByte: 0, EndByte: len("echo " + ref)}, true},
		{"stored_in_a_file", "echo " + ref + "\nstore -i '" + ref + "'", toolcontract.SourceSpan{StartByte: 0, EndByte: len("echo " + ref)}, true},
		{"printed", "echo " + ref + "\nstore '" + ref + "'", toolcontract.SourceSpan{StartByte: 0, EndByte: len("echo " + ref)}, false},
		{"only_refused_span", "echo " + ref, toolcontract.SourceSpan{StartByte: 0, EndByte: len("echo " + ref)}, false},
		{"dynamic_arg_not_static", "echo " + ref + "\ncurl -H \"Bearer $X\"", toolcontract.SourceSpan{StartByte: 0, EndByte: len("echo " + ref)}, false},
		{"unparseable_source", "if then fi (", toolcontract.SourceSpan{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reject := &toolrejection.ToolReject{Code: policycode.SecretReferenceOutsideSink}
			reject = annotateOtherResolvingReferences(t.Context(), reject, tc.source, tc.span, catalog, natives)
			got, _ := reject.Data["secret_other_references_resolve"].(bool)
			if got != tc.wantMark {
				t.Fatalf("secret_other_references_resolve = %v, want %v", got, tc.wantMark)
			}
		})
	}
	already := &toolrejection.ToolReject{Code: policycode.SecretReferenceOutsideSink, Data: map[string]any{"secret_other_references_resolve": true}}
	annotateOtherResolvingReferences(t.Context(), already, "echo hi", toolcontract.SourceSpan{}, catalog, natives)
	annotateOtherResolvingReferences(t.Context(), &toolrejection.ToolReject{Code: policycode.WritePathDenied}, "echo "+ref, toolcontract.SourceSpan{}, catalog, natives)
}

func TestAnnotateLiveSecretVariables(t *testing.T) {
	annotateLiveSecretVariables(t.Context(), nil, nil)
	annotateLiveSecretVariables(t.Context(), &toolrejection.ToolReject{Code: policycode.ToolArgsInvalid}, &programRun{})

	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "live-chat", testdbseed.DefaultProjectID)
	values := credentialstoretest.Open(t, credentialstore.Slot{
		Path:      filepath.Join(t.TempDir(), credentialstore.VaultBasename),
		Namespace: credentialstore.NamespaceManagedSecrets,
		Context:   "test managed secret",
	}, func(id string) bool { _, err := uuid.Parse(id); return err == nil })
	svc := secretcap.NewWithStore(database, values, nil)
	_, err := svc.Generate(t.Context(), secretcap.GenerateRequest{
		ProjectID: testdbseed.DefaultProjectID, ChatSessionID: "live-chat", SessionID: "live-chat",
		OperationID: "live-op-1", Name: "Grafana Pass", Variable: "GRAFANA_PASS", Purpose: "test",
	})
	testutil.FailErr(t, "generate secret", err)

	secrets := &toolexecution.Secrets{}
	secrets.SetSecretResolver(svc)
	run := &programRun{
		executor: &toolexecution.Executor{Secrets: secrets},
		tc: tools.ToolContext{
			Identity: tools.InvocationIdentity{ProjectID: testdbseed.DefaultProjectID, SessionID: "live-chat"},
		},
	}
	reject := &toolrejection.ToolReject{Code: policycode.SecretVariableUnset}
	reject = annotateLiveSecretVariables(t.Context(), reject, run)
	names, ok := reject.Data["secret_variables"].([]string)
	if !ok || len(names) != 1 || names[0] != "GRAFANA_PASS" {
		t.Fatalf("secret_variables = %#v, want [GRAFANA_PASS]", reject.Data["secret_variables"])
	}
}

func TestProgramEffectAggregationPreservesStrongestUncertainty(t *testing.T) {
	t.Parallel()
	// A less certain child must not be hidden by completed work, whatever
	// order concurrent children are observed in.
	priority := []toolcontract.EffectCertainty{"", toolcontract.EffectNone, toolcontract.EffectCompleted, toolcontract.EffectAttempted, toolcontract.EffectUnknown}
	for i, a := range priority {
		for j, b := range priority {
			outcome := ProgramOutcome{NonzeroExecutions: []ProgramExecutionOutcome{
				{EffectCertainty: string(a)}, {EffectCertainty: string(b)},
			}}
			if got, want := programReceiptCertainty(outcome), priority[max(i, j)]; got != want {
				t.Errorf("aggregate %q and %q: got %q, want %q", a, b, got, want)
			}
		}
	}
	for _, invalid := range []string{"undeclared", " "} {
		outcome := ProgramOutcome{CompletedEffects: 1, NonzeroExecutions: []ProgramExecutionOutcome{{EffectCertainty: invalid}}}
		if got := programReceiptCertainty(outcome); got != toolcontract.EffectUnknown {
			t.Errorf("malformed child fact %q yielded %q", invalid, got)
		}
	}
}

type captureSourceRuns struct {
	runs []tools.SourceRunCapture
}

func (c *captureSourceRuns) RecordSourceRunEvidence(_ context.Context, _ string, _ *api.Session, _ string, run tools.SourceRunCapture) {
	c.runs = append(c.runs, run)
}

type stubSessionOwner struct {
	sess *api.Session
}

func (s stubSessionOwner) Get(_ context.Context, _ string) (*api.Session, error) {
	return s.sess, nil
}

// TestDelayedVerificationHookReadErrorIsUnverifiable verifies that when
// delayedVerificationHook.settle cannot read the program's lost-failure facts,
// it settles the verdict as unverifiable rather than passed.
func TestDelayedVerificationHookReadErrorIsUnverifiable(t *testing.T) {
	cases := []struct {
		name     string
		recorder *invocation.SQLRecorder
	}{
		{name: "nil recorder", recorder: nil},
		{name: "unconfigured recorder", recorder: invocation.NewSQLRecorder(nil)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runs := &captureSourceRuns{}
			toolCtx := tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: "sess-1", ToolCallID: "call-1"},
				Source: tools.InvocationSource{
					Roots:        []projectroot.RootRef{{ID: "r1", Label: "ws", Path: t.TempDir(), IsPrimary: true}},
					ActiveRootID: "r1",
				},
			}
			toolCtx.Execution.VerificationCheck = true
			paths, err := projectpaths.NewProgramPaths(t.Context(), nil, toolCtx, "")
			if err != nil {
				t.Fatalf("new program paths: %v", err)
			}
			status := 0
			hook := &delayedVerificationHook{
				run: &programRun{
					source: "go test ./...",
					tool:   "command",
					tc:     toolCtx,
				},
				paths:      paths,
				sources:    &checkSources{},
				checks:     &programChecks{},
				settler:    objective.Settler{Recorder: tc.recorder},
				sourceRuns: runs,
				sessions:   stubSessionOwner{sess: &api.Session{ID: "sess-1"}},
			}
			hook.settle(t.Context(), ProgramOutcome{ProgramID: "prog-1", Status: 0}, toolcontract.ProgramSettlement{
				State:  api.CommandProgramStateCompleted,
				Status: &status,
			})
			if len(runs.runs) != 1 {
				t.Fatalf("recorded %d source runs, want 1", len(runs.runs))
			}
			if got := runs.runs[0].Verdict; got != api.SourceVerdictUnverifiable {
				t.Fatalf("verdict = %q, want %q", got, api.SourceVerdictUnverifiable)
			}
		})
	}
}
