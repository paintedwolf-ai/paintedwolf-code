package promptloop

import (
	"context"
	"database/sql"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type testMessageStreams struct {
	cachelive   func(string, string, string, []string, int)
	cachereplay func(string, string, []string)
	project     func(context.Context, string, api.Message) error
	finish      func(context.Context, string)
}

func (s *testMessageStreams) CacheComposing(string, string, int) {}

func (s *testMessageStreams) CacheLive(sessionID, messageID, content string, tokens []string, generating int) {
	if s.cachelive != nil {
		s.cachelive(sessionID, messageID, content, tokens, generating)
	}
}
func (s *testMessageStreams) CacheReplay(messageID, content string, tokens []string) {
	if s.cachereplay != nil {
		s.cachereplay(messageID, content, tokens)
	}
}
func (s *testMessageStreams) Project(ctx context.Context, sessionID string, message api.Message) error {
	if s.project != nil {
		return s.project(ctx, sessionID, message)
	}
	return nil
}
func (s *testMessageStreams) Finish(ctx context.Context, sessionID string) {
	if s.finish != nil {
		s.finish(ctx, sessionID)
	}
}

// stockPolicyCode resolves a stored code as a session whose catalog holds only
// stock rows does.
func stockPolicyCode(_ context.Context, _ string, id string) (policycode.Code, bool) {
	return policycode.Resolve(id)
}

// StoreDeps keeps history unchanged while wiring the session repository.
func StoreDeps(st *store.Repositories) PromptLoopDeps {
	return PromptLoopDeps{
		Context: ContextDeps{
			ResolveEffectiveMode: st.ResolveEffectiveMode,
			Limits:               func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
			BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return history, nil
			},
			ProjectRootCount: func(context.Context, *api.Session) int { return 1 },
		},
		Projection: ProjectionDeps{
			AppendMessages: st.Transcript.AppendMessages,
			AppendSettledResult: func(ctx context.Context, sessionID string, msg api.Message, settle func(*sql.Tx) error) (api.Message, error) {
				rows := []api.Message{msg}
				err := st.Transcript.AppendMessagesWith(ctx, sessionID, func(tx *sql.Tx) ([]api.Message, error) { return rows, settle(tx) })
				return rows[0], err
			},
			UpdateMessage: func(ctx context.Context, sessionID, messageID string, msg api.Message) error {
				_, err := st.Transcript.UpdateMessage(ctx, sessionID, messageID, msg)
				return err
			},
			Streams: &testMessageStreams{
				project: func(ctx context.Context, sessionID string, msg api.Message) error {
					return st.Transcript.PatchLiveProjection(ctx, sessionID, msg.ID, msg.Content, msg.ToolCalls)
				},
			},
			AppendDraftVersion:          st.Transcript.AppendDraftVersion,
			CountDraftVersions:          st.Transcript.CountDraftVersions,
			SettledModelOutputIteration: st.Turns.SettledModelOutputIteration,
		},
		Tools: ToolsDeps{PolicyCode: stockPolicyCode},
	}
}

func taskCallArgs(agentType, goal string) map[string]any {
	return map[string]any{
		"agent_type": agentType,
		"brief":      map[string]any{"goal": goal, "done_when": []any{"Return grounded results."}},
	}
}

func taskArgsWithScope(goal, path string) map[string]any {
	args := taskCallArgs("implementer", goal)
	args["scope"] = map[string]any{"paths": []any{path}}
	return args
}

// emptyEvidenceLedger satisfies closeout grounding in unit tests when no ledger is wired.
type emptyEvidenceLedger struct{}

func (emptyEvidenceLedger) LoadLedger(context.Context, string) (evidence.Ledger, error) {
	return evidence.Ledger{}, nil
}

func (emptyEvidenceLedger) WorkerLegs(context.Context, string, time.Time) ([]guidance.EvidenceLeg, error) {
	return nil, nil
}

func (emptyEvidenceLedger) WatchMatches(context.Context, string, time.Time) ([]string, error) {
	return nil, nil
}

// NewPromptLoopForTest wires a PromptLoop for unit and integration tests.
func NewPromptLoopForTest(deps PromptLoopDeps) *PromptLoop {
	if deps.Context.ResolveEffectiveMode == nil {
		deps.Context.ResolveEffectiveMode = func(_ context.Context, id string) (store.RootAuthority, error) {
			return store.RootAuthority{RootSessionID: id, Mode: api.SessionModeAgent, Started: true}, nil
		}
	}
	if deps.Context.Policy == nil && deps.Context.Tools != nil {
		deps.Context.Policy = registryTestPolicy{metas: deps.Context.Tools.List()}
	}
	if deps.Context.HostFacts == nil {
		deps.Context.HostFacts = testHostFacts
	}
	if deps.Context.SwapObservedSessionMode == nil {
		deps.Context.SwapObservedSessionMode = observedModes()
	}
	if deps.Projection.UpdateMessage == nil {
		deps.Projection.UpdateMessage = func(_ context.Context, _, _ string, _ api.Message) error { return nil }
	}
	if deps.Closeout.EvidenceLedger == nil {
		deps.Closeout.EvidenceLedger = emptyEvidenceLedger{}
	}
	if deps.Closeout.EvaluateCloseoutBlock == nil {
		// Unit harnesses that assert OAR closeout blocks wire a real EvaluateCloseoutBlock.
		deps.Closeout.EvaluateCloseoutBlock = func(context.Context, *api.Session, *oar.GuardContext) (*oar.Decision, error) {
			return nil, nil
		}
	}
	if appendRows := deps.Projection.AppendMessages; deps.Projection.AppendSettledResult == nil && appendRows != nil {
		deps.Projection.AppendSettledResult = func(ctx context.Context, sessionID string, msg api.Message, settle func(*sql.Tx) error) (api.Message, error) {
			if err := settle(nil); err != nil {
				return msg, err
			}
			return msg, appendRows(ctx, sessionID, msg)
		}
	}
	return NewPromptLoop(deps)
}

type registryTestPolicy struct {
	metas []tools.ToolMeta
}

func (p registryTestPolicy) ListForPrompt(context.Context, *api.Session, string) []tools.ToolMeta {
	return append([]tools.ToolMeta(nil), p.metas...)
}

func (registryTestPolicy) EvaluateInvoke(context.Context, *api.Session, string, map[string]any) error {
	return nil
}

// testHostFacts is a one-root session with the shipped profiles and web search on.
func testHostFacts(_ context.Context, sess *api.Session) (prompts.HostFacts, error) {
	profiles, err := sandbox.LoadToolProfiles()
	if err != nil {
		return prompts.HostFacts{}, err
	}
	mode := string(api.SessionModeAgent)
	if sess != nil && sess.Mode == api.SessionModeAsk {
		mode = string(api.SessionModeAsk)
	}
	return prompts.HostFacts{SessionMode: mode, Profiles: profiles, RootCount: 1, WebSearch: true}, nil
}

// observedModes stands in for the runtime's observed session modes.
func observedModes() func(sessionID string, mode api.SessionMode) (api.SessionMode, bool) {
	observed := &sync.Map{}
	return func(sessionID string, mode api.SessionMode) (api.SessionMode, bool) {
		prev, ok := observed.Swap(sessionID, mode)
		if !ok {
			return "", false
		}
		m, _ := prev.(api.SessionMode)
		return m, m != ""
	}
}
