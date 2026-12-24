package gitadmin

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/modelfeed"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/coordinatorcontrol"
	"github.com/lycaon/lycaon/internal/session/promptsource"
	"github.com/lycaon/lycaon/internal/testutil"
)

type draftProvider struct {
	calls []modelcall.CompletionRequest
}

func (*draftProvider) ID() string                       { return "draft" }
func (*draftProvider) Models() []modelcall.ModelInfo    { return []modelcall.ModelInfo{{ID: "lite"}} }
func (*draftProvider) Profile() providerprofile.Profile { return providerprofile.Profile{} }
func (p *draftProvider) Complete(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	p.calls = append(p.calls, req)
	return &modelcall.Completion{Content: "Subject\n\nBody"}, nil
}
func (*draftProvider) Stream(context.Context, modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	return nil, errors.New("unexpected streaming draft")
}

func TestCommitDraftHostPolicyAndAttribution(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	t.Setenv("LYCAON_DEV", "1")
	t.Setenv("LYCAON_LLM_MOCK", "1")
	dir := t.TempDir()
	for _, policy := range []llm.UtilityCallsPolicy{llm.UtilityCallsEnabled, llm.UtilityCallsDisabled} {
		feed, err := modelfeed.New(modelfeed.Options{GetBytes: func(context.Context, string) ([]byte, error) {
			return nil, errors.New("offline")
		}})
		testutil.FailErr(t, "model feed", err)
		svc, err := llm.NewService(t.Context(), nil, nil, feed, policy)
		testutil.FailErr(t, "service", err)
		t.Cleanup(func() { testutil.FailErr(t, "close service", svc.Close(context.Background())) })
		provider := &draftProvider{}
		svc.Registry.SetOutboundSecretScreen(llm.NewModelSecretScreen(nil, nil))
		testutil.FailErr(t, "register", svc.Registry.Register(provider))
		testutil.FailErr(t, "lite route", svc.Policy.Update(llm.SettingsScopeGlobal, "", testutil.SetTo(llm.ModelPolicy{
			Lite: llm.ModelRef{ProviderID: provider.ID(), Model: "lite"},
		})))
		handler := &Handler{LLMService: svc, Sessions: &session.Host{
			Coordinator: &coordinatorcontrol.Service{Model: &promptsource.Model{}},
		}}
		subject, err := handler.draftCommitMessage(t.Context(), dir, "+new line")
		if policy == llm.UtilityCallsDisabled {
			if !errors.Is(err, compaction.ErrNoLiteProvider) || subject != "" || len(provider.calls) != 0 {
				t.Fatalf("disabled draft: %q, %v, calls=%d", subject, err, len(provider.calls))
			}
			continue
		}
		testutil.FailErr(t, "draft", err)
		if subject != "Subject" || len(provider.calls) != 1 {
			t.Fatalf("draft: %q, calls=%d", subject, len(provider.calls))
		}
		call := provider.calls[0]
		if call.Debug.ProducerKind != modelcall.ProducerCommitDraft || call.Debug.ProjectDir != dir || call.Composition != modelcall.CompositionHostUtility {
			t.Fatalf("draft ownership: %+v, composition=%v", call.Debug, call.Composition)
		}
	}
}
