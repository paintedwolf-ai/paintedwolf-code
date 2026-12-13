package promptloop_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPromptLoopEnforcesRawRecordBoundAcrossCoordinatorAndWorker(t *testing.T) {
	cfg, err := toolschema.LoadSchemaDir(filepath.Join("..", "..", "..", "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	testutil.FailErr(t, "load recall schema", err)
	meta, ok := cfg.ToolMeta(recall.ToolName)
	if !ok {
		t.Fatal("recall schema missing")
	}

	const exactPrefix = `{"view":"worker.history","params":{"worker":"`
	const exactSuffix = `"}}`
	exactWorker := strings.Repeat("a", recall.MaxRecordPayloadBytes-len(exactPrefix)-len(exactSuffix))
	exact16k := `{"record":` + exactPrefix + exactWorker + exactSuffix + `}`
	over16kPlus1 := `{"record":` + exactPrefix + exactWorker + "b" + exactSuffix + `}`
	overWhitespace := `{"record":{"view":"worker.history","params":{` + strings.Repeat(" ", recall.MaxRecordPayloadBytes+64) + `"worker":"scout"}}}`
	outerPaddedValid := `{"record":` + strings.Repeat(" ", recall.MaxRecordPayloadBytes+64) + `{"view":"worker.history","params":{"worker":"scout"}}}`

	cases := []struct {
		name       string
		parentID   string
		profileID  string
		rawArgs    string
		wantAccept bool
	}{
		{"coordinator/exact-16k", "", "coordinator", exact16k, true},
		{"coordinator/outer-padded-valid", "", "coordinator", outerPaddedValid, true},
		{"coordinator/16k-plus-1", "", "coordinator", over16kPlus1, false},
		{"coordinator/whitespace-inside-record", "", "coordinator", overWhitespace, false},
		{"worker/whitespace-inside-record", "coord-parent", "implementer", overWhitespace, false},
		{"worker/exact-16k", "coord-parent", "implementer", exact16k, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "store.db"))
			sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
			sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			testdbseed.InsertSessionWithRoot(t, sqlDB, sess.ID, testdbseed.DefaultProjectID, dir)

			dispatched := 0
			svc := recall.NewService(sqlDB, dir)
			testutil.FailErr(t, "bind worker.history", native.BindRecallDomainViews(svc, native.DomainViewBindings{
				WorkerHistory: func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
					dispatched++
					return `{"worker":"scout","messages":[],"rounds":[]}`, nil
				},
			}))
			svc.SetRecordAuthorizer(native.TurnReachRecordAuthorizer(svc.RecordRegistry()))
			svc.SetRecordOperationGate(func(context.Context, recall.Caller, string, string, map[string]any) error { return nil })

			reg := toolstest.NewRegistry()
			testutil.FailErr(t, "register recall", native.RegisterRecallTool(reg, svc))
			def, _ := reg.Definition(recall.ToolName)
			def.Meta.ArgsSchema = meta.ArgsSchema
			testutil.FailErr(t, "publish recall schema", reg.RegisterDefinition(def))

			slot := &providerwire.StreamTool{ID: "call-" + strings.ReplaceAll(tc.name, "/", "-"), Name: recall.ToolName}
			slot.Args.WriteString(tc.rawArgs)
			calls := providerwire.CollectToolCalls(map[int]*providerwire.StreamTool{0: slot}, false, true)
			if len(calls) != 1 || calls[0].ArgsMalformed {
				t.Fatalf("CollectToolCalls failed: %+v", calls)
			}

			rec := newRecordingRecorder()
			deps := promptloop.StoreDeps(sessionStore)
			deps.Context.Tools, deps.Tools.Invocations = reg, rec
			deps.Context.Limits = loopTestLimits(2)
			deps.Model.LLM = &sequentialLLMClient{completions: []*modelcall.Completion{{ToolCalls: calls}, {Content: "Done"}}}

			_, err = promptloop.NewPromptLoopForTest(deps).Run(t.Context(), promptloop.PromptRunInput{
				SessionID: sess.ID, Session: sess, History: userHistory("Read worker history"), ProfileID: tc.profileID,
				ToolCtx: tools.ToolContext{
					Identity: tools.InvocationIdentity{SessionID: sess.ID, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: tc.parentID},
					Turn:     tools.InvocationTurn{TurnOfferedToolNames: []string{recall.ToolName, "worker_history"}},
				},
			})
			testutil.FailErr(t, "run prompt loop", err)
			_, settlement := rec.only(t)

			if tc.wantAccept {
				if settlement.Status != api.InvocationStatusCompleted || dispatched != 1 {
					t.Fatalf("expected completion with 1 dispatch, got status=%s dispatched=%d failure=%+v",
						settlement.Status, dispatched, settlement.Failure)
				}
				return
			}
			if settlement.Status != api.InvocationStatusRejected || settlement.Failure == nil || settlement.Failure.Code != "RECALL_RECORD_INVALID" || dispatched != 0 {
				t.Fatalf("expected RECALL_RECORD_INVALID before dispatch, got status=%s dispatched=%d failure=%+v",
					settlement.Status, dispatched, settlement.Failure)
			}
		})
	}
}
