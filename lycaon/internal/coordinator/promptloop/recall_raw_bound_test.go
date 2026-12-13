package promptloop_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/pkg/api"
)

func runPromptLoopRecallCall(
	t *testing.T,
	meta toolschema.Meta,
	isWorker bool,
	profileID string,
	loadedTools func(string) map[string]bool,
	call api.ToolCall,
) (api.InvocationStatus, *api.InvocationFailure, int) {
	t.Helper()
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "store.db"))
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	rootSess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create root session", err)
	sess := rootSess
	if isWorker {
		child, childErr := sessionStore.Sessions.CreateChild(t.Context(), rootSess, api.SpawnChildRequest{AgentType: "repo-researcher"})
		testutil.FailErr(t, "create child session", childErr)
		reloaded, getErr := sessionStore.Sessions.Get(t.Context(), child.ID)
		testutil.FailErr(t, "reload child session", getErr)
		if !reloaded.IsWorkerChild() || reloaded.ParentSessionID != rootSess.ID {
			t.Fatalf("expected persisted worker child session, got parent=%q isWorker=%v", reloaded.ParentSessionID, reloaded.IsWorkerChild())
		}
		sess = reloaded
	}
	testdbseed.InsertSessionWithRoot(t, sqlDB, sess.ID, testdbseed.DefaultProjectID, dir)

	dispatched := 0
	svc := recall.NewService(sqlDB, dir)
	testutil.FailErr(t, "bind domain views", native.BindRecallDomainViews(svc, native.DomainViewBindings{
		SourceHistory: func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
			dispatched++
			return `{"mode":"lines","rows":[]}`, nil
		},
		WorkerHistory: func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
			dispatched++
			return `{"worker":"scout","messages":[],"rounds":[]}`, nil
		},
	}))
	svc.SetRecordAuthorizer(native.TurnReachRecordAuthorizer(svc.RecordRegistry()))
	svc.SetRecordOperationGate(func(context.Context, recall.Caller, string, string, map[string]any) error { return nil })

	rt, err := toolhost.NewRuntime(toolhost.RuntimeConfig{
		ConfigRoot: filepath.Join("..", "..", ".."),
		Catalog:    extpackstest.StockCatalog(t),
	})
	testutil.FailErr(t, "toolhost.NewRuntime", err)
	schemas, err := toolschema.LoadSchemaDir(filepath.Join("..", "..", "..", "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	testutil.FailErr(t, "load schemas", err)

	reg := rt.Registry
	testutil.FailErr(t, "register recall", native.RegisterRecallTool(reg, svc))
	testutil.FailErr(t, "register source_history", reg.Register("source_history", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		return `{}`, nil
	}))
	testutil.FailErr(t, "register worker_history", reg.Register("worker_history", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		return `{}`, nil
	}))
	def, _ := reg.Definition(recall.ToolName)
	def.Meta.ArgsSchema = meta.ArgsSchema
	testutil.FailErr(t, "publish recall schema", reg.RegisterDefinition(def))
	rt.Executor.Metadata.SetToolSchemas(schemas)

	policyEngine := toolpolicy.NewEngine(toolpolicy.EngineDeps{
		ToolLister:       rt.Executor.Metadata,
		ProjectRootCount: func(context.Context, *api.Session) int { return 1 },
		ProjectChat:      func(context.Context, *api.Session) bool { return true },
	})

	rec := newRecordingRecorder()
	deps := promptloop.StoreDeps(sessionStore)
	deps.Context.Policy = policyEngine
	deps.Context.ProjectRootCount = func(context.Context, *api.Session) int { return 1 }
	deps.Context.HostFacts = func(_ context.Context, _ *api.Session) (prompts.HostFacts, error) {
		profiles, profErr := sandbox.LoadToolProfiles()
		if profErr != nil {
			return prompts.HostFacts{}, profErr
		}
		return prompts.HostFacts{SessionMode: string(api.SessionModeAgent), Profiles: profiles, RootCount: 1}, nil
	}
	deps.Context.LoadedTools = loadedTools
	deps.Context.Tools, deps.Tools.Invocations = reg, rec
	deps.Context.Limits = loopTestLimits(2)
	deps.Model.LLM = &sequentialLLMClient{completions: []*modelcall.Completion{{ToolCalls: []api.ToolCall{call}}, {Content: "Done"}}}

	_, err = promptloop.NewPromptLoopForTest(deps).Run(t.Context(), promptloop.PromptRunInput{
		SessionID: sess.ID, Session: sess, History: userHistory("Inspect source history"), ProfileID: profileID,
		ToolCtx: tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: sess.ID, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: sess.ParentSessionID},
		},
	})
	testutil.FailErr(t, "run prompt loop", err)
	_, settlement := rec.only(t)
	return settlement.Status, settlement.Failure, dispatched
}

func TestPromptLoopEnforcesRawRecordBoundAcrossCoordinatorAndWorker(t *testing.T) {
	cfg, err := toolschema.LoadSchemaDir(filepath.Join("..", "..", "..", "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	testutil.FailErr(t, "load recall schema", err)
	meta, ok := cfg.ToolMeta(recall.ToolName)
	if !ok {
		t.Fatal("recall schema missing")
	}

	// Coordinator's implement_investigate surface places recall and source_history
	// on floor (immediately offered) and worker_history in loadable (offered only
	// when loaded). worker_readonly places source_history in sticky and never
	// grants worker_history.
	recallOnlyLoaded := func(string) map[string]bool {
		return map[string]bool{"recall": true}
	}
	sourceHistoryLoaded := func(string) map[string]bool {
		return map[string]bool{"recall": true, "source_history": true}
	}
	workerHistoryLoaded := func(string) map[string]bool {
		return map[string]bool{"recall": true, "worker_history": true}
	}

	const exactPrefix = `{"view":"source.history","params":{"mode":"lines","path":"`
	const exactSuffix = `"}}`
	exactPath := strings.Repeat("a", recall.MaxRecordPayloadBytes-len(exactPrefix)-len(exactSuffix))
	exact16k := `{"record":` + exactPrefix + exactPath + exactSuffix + `}`
	over16kPlus1 := `{"record":` + exactPrefix + exactPath + "b" + exactSuffix + `}`
	overWhitespace := `{"record":{"view":"source.history","params":{` + strings.Repeat(" ", recall.MaxRecordPayloadBytes+64) + `"mode":"lines","path":"a.go"}}}`
	outerPaddedValid := `{"record":` + strings.Repeat(" ", recall.MaxRecordPayloadBytes+64) + `{"view":"source.history","params":{"mode":"lines","path":"a.go"}}}`
	ungrantedWorkerHist := `{"record":{"view":"worker.history","params":{"worker":"scout"}}}`

	cases := []struct {
		name       string
		isWorker   bool
		profileID  string
		loaded     func(string) map[string]bool
		rawArgs    string
		wantCode   string
		wantAccept bool
	}{
		{"coordinator/exact-16k", false, "coordinator", sourceHistoryLoaded, exact16k, "", true},
		{"coordinator/outer-padded-valid", false, "coordinator", sourceHistoryLoaded, outerPaddedValid, "", true},
		{"coordinator/16k-plus-1", false, "coordinator", sourceHistoryLoaded, over16kPlus1, "RECALL_RECORD_INVALID", false},
		{"coordinator/whitespace-inside-record", false, "coordinator", sourceHistoryLoaded, overWhitespace, "RECALL_RECORD_INVALID", false},
		{"coordinator/unloaded-sticky-denied", false, "coordinator", recallOnlyLoaded, ungrantedWorkerHist, "RECALL_SCOPE_NOT_PERMITTED", false},
		{"coordinator/loaded-sticky-worker-history", false, "coordinator", workerHistoryLoaded, ungrantedWorkerHist, "", true},
		{"worker/exact-16k", true, "worker_readonly", sourceHistoryLoaded, exact16k, "", true},
		{"worker/whitespace-inside-record", true, "worker_readonly", sourceHistoryLoaded, overWhitespace, "RECALL_RECORD_INVALID", false},
		{"worker/ungranted-reader-denied", true, "worker_readonly", sourceHistoryLoaded, ungrantedWorkerHist, "RECALL_SCOPE_NOT_PERMITTED", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			slot := &providerwire.StreamTool{ID: "call-" + strings.ReplaceAll(tc.name, "/", "-"), Name: recall.ToolName}
			slot.Args.WriteString(tc.rawArgs)
			calls := providerwire.CollectToolCalls(map[int]*providerwire.StreamTool{0: slot}, false, true)
			if len(calls) != 1 || calls[0].ArgsMalformed {
				t.Fatalf("CollectToolCalls failed: %+v", calls)
			}

			status, failure, dispatched := runPromptLoopRecallCall(t, meta, tc.isWorker, tc.profileID, tc.loaded, calls[0])
			if tc.wantAccept {
				if status != api.InvocationStatusCompleted || dispatched != 1 {
					t.Fatalf("expected completion with 1 dispatch, got status=%s dispatched=%d failure=%+v",
						status, dispatched, failure)
				}
				return
			}
			// Native tool-handler ToolReject refusals settle as InvocationStatusError
			// with Failure.Class == "host_rejection" (distinct from pre-handler schema
			// rejections which settle as InvocationStatusRejected).
			if status != api.InvocationStatusError || failure == nil || failure.Code != tc.wantCode || dispatched != 0 {
				t.Fatalf("expected error settlement with %s before dispatch, got status=%s dispatched=%d failure=%+v",
					tc.wantCode, status, dispatched, failure)
			}
		})
	}
}

func TestPromptLoopRawRecordBoundIsInvocationLocalAcrossSameAndRewrittenIDs(t *testing.T) {
	cfg, err := toolschema.LoadSchemaDir(filepath.Join("..", "..", "..", "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	testutil.FailErr(t, "load recall schema", err)
	meta, ok := cfg.ToolMeta(recall.ToolName)
	if !ok {
		t.Fatal("recall schema missing")
	}
	sourceHistoryLoaded := func(string) map[string]bool {
		return map[string]bool{"recall": true, "source_history": true}
	}

	overWhitespace := `{"record":{"view":"source.history","params":{` + strings.Repeat(" ", recall.MaxRecordPayloadBytes+64) + `"mode":"lines","path":"a.go"}}}`
	validSmall := `{"record":{"view":"source.history","params":{"mode":"lines","path":"a.go"}}}`

	decodeCall := func(id, raw string) api.ToolCall {
		slot := &providerwire.StreamTool{ID: id, Name: recall.ToolName}
		slot.Args.WriteString(raw)
		calls := providerwire.CollectToolCalls(map[int]*providerwire.StreamTool{0: slot}, false, true)
		if len(calls) != 1 || calls[0].ArgsMalformed {
			t.Fatalf("CollectToolCalls(%q) failed: %+v", id, calls)
		}
		return calls[0]
	}

	assertOutcome := func(t *testing.T, isWorker bool, profileID string, call api.ToolCall, wantAccept bool) {
		t.Helper()
		status, failure, dispatched := runPromptLoopRecallCall(t, meta, isWorker, profileID, sourceHistoryLoaded, call)
		if wantAccept {
			if status != api.InvocationStatusCompleted || dispatched != 1 {
				t.Fatalf("expected completion with 1 dispatch, got status=%s dispatched=%d failure=%+v",
					status, dispatched, failure)
			}
			return
		}
		if status != api.InvocationStatusError || failure == nil || failure.Code != "RECALL_RECORD_INVALID" || dispatched != 0 {
			t.Fatalf("expected error settlement with RECALL_RECORD_INVALID before dispatch, got status=%s dispatched=%d failure=%+v",
				status, dispatched, failure)
		}
	}

	// 1. Interleaved same-ID calls decoded before dispatch in BOTH orders.
	t.Run("same-id/oversized-then-valid", func(t *testing.T) {
		overCall := decodeCall("shared-call-id", overWhitespace)
		validCall := decodeCall("shared-call-id", validSmall)
		assertOutcome(t, false, "coordinator", overCall, false)
		assertOutcome(t, true, "worker_readonly", validCall, true)
	})
	t.Run("same-id/valid-then-oversized", func(t *testing.T) {
		validCall := decodeCall("shared-call-id", validSmall)
		overCall := decodeCall("shared-call-id", overWhitespace)
		assertOutcome(t, true, "worker_readonly", validCall, true)
		assertOutcome(t, false, "coordinator", overCall, false)
	})

	// 2. Empty ID and rewritten/normalized ID after decode still enforce the raw bound.
	t.Run("empty-id-oversized", func(t *testing.T) {
		overCall := decodeCall("", overWhitespace)
		overCall.ID = "assigned-later"
		assertOutcome(t, false, "coordinator", overCall, false)
	})
	t.Run("rewritten-id-oversized", func(t *testing.T) {
		overCall := decodeCall("  orig-id  ", overWhitespace)
		overCall.ID = "normalized-id"
		assertOutcome(t, true, "worker_readonly", overCall, false)
	})
}
