package curation

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/policytest"
	"github.com/lycaon/lycaon/internal/llm/providers/nativegen"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type capacityRoots struct{}

func (capacityRoots) SettingsRoots(context.Context, *wire.Session) ([]string, error) { return nil, nil }

type capacityAdmission struct{}

func (capacityAdmission) WithSessionTreeAdmission(_ context.Context, _ string, fn func() error) error {
	return fn()
}

type recordingNaming struct {
	calls atomic.Int32
}

func (n *recordingNaming) SessionFromPrompt(context.Context, *wire.Session, string) {
	n.calls.Add(1)
}
func (n *recordingNaming) ProjectFromPrompt(context.Context, *wire.Session, string) {}

type noopWarming struct{}

func (noopWarming) DeclaredURLs(context.Context, string, string, string, string) {}

func TestCurationSharesAliasedRuntime(t *testing.T) {
	runtime := nativegen.NewRuntime(nativegen.RuntimeConfig{})
	defer runtime.Close()
	independent := nativegen.NewRuntime(nativegen.RuntimeConfig{})
	defer independent.Close()
	registry := &llm.Registry{}
	for id, owner := range map[string]*nativegen.Runtime{"coordinator": runtime, "utility": runtime, "independent": independent} {
		testutil.FailErr(t, "register native provider", registry.Register(nativegen.New(id, nativegen.Options{Runtime: owner})))
	}
	for _, tc := range []struct {
		id     string
		shared bool
	}{
		{"", true}, {"coordinator", true}, {"utility", true}, {"independent", false}, {"missing", false},
	} {
		t.Run(tc.id, func(t *testing.T) {
			naming := &recordingNaming{}
			service := New(nil, capacityRoots{}, capacityAdmission{}, naming, noopWarming{})
			service.SetModelSources(policytest.New(t, llm.ModelPolicy{
				Coordinator: llm.ModelRef{ProviderID: "coordinator", Model: "gemma4:e4b"},
				Lite:        llm.ModelRef{ProviderID: "utility", Model: "gemma4:e4b"},
			}), registry)
			sess := &wire.Session{ID: "sess-" + tc.id, ProviderID: tc.id}
			if got := service.SharesCoordinatorCapacity(t.Context(), sess); got != tc.shared {
				t.Fatalf("shared = %v, want %v", got, tc.shared)
			}
			release := service.Begin(t.Context(), sess, "Name this session")
			if release == nil {
				t.Fatal("missing curation release closure")
			}
			service.Wait(t.Context())
			if tc.shared {
				if got := naming.calls.Load(); got != 0 {
					t.Fatalf("shared curation ran before release: calls=%d want 0", got)
				}
				release()
				service.Wait(t.Context())
				if got := naming.calls.Load(); got != 1 {
					t.Fatalf("shared curation did not dispatch after release: calls=%d want 1", got)
				}
			} else {
				if got := naming.calls.Load(); got != 1 {
					t.Fatalf("independent curation did not dispatch immediately: calls=%d want 1", got)
				}
				release()
				service.Wait(t.Context())
				if got := naming.calls.Load(); got != 1 {
					t.Fatalf("independent curation release re-dispatched: calls=%d want 1", got)
				}
			}
		})
	}
}
