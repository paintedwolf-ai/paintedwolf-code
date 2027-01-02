package assembly

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/requestframe"
)

func requestSources(t *testing.T, engine *AssemblyEngine, sess *api.Session, history []api.Message) ([]api.Message, []modelcall.PromptSourceEntry) {
	t.Helper()
	engine.cache.BeginTurn(sess.ID)
	frame := inject.CoordinatorTurnFrame{RunContext: api.CoordinatorRunContext{PhaseCoordinatorSurface: "implement_investigate"}}
	msgs, err := engine.BuildCompletionMessages(t.Context(), sess, history, &frame)
	testutil.FailErr(t, "assemble the request", err)
	return msgs, modelcall.BuildPromptProvenance(msgs, nil, sess.ID, sess.AgentType, "").Sources
}

// The first system message names the host fact that changed its text.
func TestSystemPromptChangeNamesItsInput(t *testing.T) {
	web := false
	engine := &AssemblyEngine{}
	engine.SetDeps(withTestTurnReader(AssemblyDeps{
		Prompts:          prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: kickTestRoot(t)}),
		WebSearchEnabled: func() bool { return web },
	}))
	sess := &api.Session{ID: "sources", AgentType: "coordinator", Posture: api.SessionPostureBuild, WorkspacePath: t.TempDir()}
	history := []api.Message{{ID: "u1", Ord: 1, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Go"}}
	receipts := func(before, after []modelcall.PromptSourceEntry) []modelcall.PromptChangeReceipt {
		prior := map[string]modelcall.PromptSourceEntry{}
		for _, entry := range before {
			prior[entry.SourceID] = entry
		}
		return modelcall.StandingState{}.TransitionReceipts(modelcall.StandingState{}, prior, after)
	}
	_, first := requestSources(t, engine, sess, history)
	_, same := requestSources(t, engine, sess, history)
	if got := receipts(first, same); len(got) != 0 {
		t.Fatalf("an unchanged prompt has receipts: %+v", got)
	}
	web = true
	_, changed := requestSources(t, engine, sess, history)
	got := receipts(first, changed)
	if len(got) != 1 || got[0].Reason != string(modelcall.StandingAuthorityInputs) || !got[0].Covers(changed[0]) {
		t.Fatalf("receipts = %+v", got)
	}
}

// A notice for one request stands outside the prefix a provider caches, so the
// next request without it still reads that prefix.
func TestRequestNoticeStandsOutsideCachedHistory(t *testing.T) {
	engine := &AssemblyEngine{}
	engine.SetDeps(withTestTurnReader(AssemblyDeps{
		Prompts: prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: kickTestRoot(t)}),
	}))
	sess := &api.Session{ID: "notice", AgentType: "coordinator", Posture: api.SessionPostureBuild, WorkspacePath: t.TempDir()}
	history := []api.Message{
		{ID: "u1", Ord: 1, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Go"},
		{ID: "once", RequestAssembly: requestframe.State{Role: requestframe.RequestNotice}, Role: api.MessageRoleSystem, Origin: api.MessageOriginHost, Visibility: api.MessageVisibilityInternal, Content: "The files changed."},
	}
	msgs, sources := requestSources(t, engine, sess, history)
	if at := promptCacheMarkedIndex(msgs); at < 0 || msgs[at].ID != "u1" {
		t.Fatalf("cached history ends at row %d of %d", at, len(msgs))
	}
	for _, entry := range sources {
		if entry.SourceID == string(modelcall.PromptSourceTierTail)+":once" {
			return
		}
	}
	t.Fatalf("the notice is not in the tail: %+v", sources)
}
