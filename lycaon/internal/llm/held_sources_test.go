package llm

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type recordingScreen struct{ seen []modelcall.CompletionRequest }

func (s *recordingScreen) Screen(_ context.Context, _ ScreenDestination, req modelcall.CompletionRequest) (modelcall.CompletionRequest, error) {
	s.seen = append(s.seen, req)
	return req, nil
}

func TestSourceLocationsStayBehindWhenARequestIsSent(t *testing.T) {
	sources := func(path string) *api.SourceContext {
		return &api.SourceContext{Locations: []api.NavigationTarget{{
			ProjectID: "project", RootID: "root", Path: path, EntryKind: api.NavigationEntryKindFile,
		}}}
	}
	for _, name := range []string{"configured provider", "development client"} {
		t.Run(name, func(t *testing.T) {
			provider := &concurrencyTrackingProvider{id: "provider", onCall: func(context.Context, modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
				ch := make(chan modelcall.StreamChunk, 1)
				ch <- modelcall.StreamChunk{Content: "see src/b.go", Done: true}
				close(ch)
				return ch, nil
			}}
			screen := &recordingScreen{}
			registry := newScreenTestRegistry(t, screen, provider)
			if name == "development client" {
				t.Setenv("LYCAON_LLM_MOCK", "1")
			}
			client := NewRoutingClient(registry, nil, provider, NewUtilityPlane(), nil, nil, func(context.Context) (*ModelSelection, error) {
				return &ModelSelection{ProviderID: provider.id, Model: "m"}, nil
			})
			req, capture := modelcall.CaptureSourceRequest(modelcall.CompletionRequest{Messages: []api.Message{
				{Role: api.MessageRoleUser, Content: "src/a.go", SourceContext: sources("src/a.go")},
				{Role: api.MessageRoleUser, Content: "src/b.go", SourceContext: sources("src/b.go"), WorkerSummary: &api.WorkerSummaryMeta{SourceContext: sources("src/c.go")}},
			}})
			// The same request goes out again when the caller repeats it.
			for range 2 {
				completion, err := client.Complete(t.Context(), req)
				testutil.FailErr(t, "complete", err)
				got := capture.ForCompletion(completion)
				if len(got.Locations) != 1 || got.Locations[0].Path != "src/b.go" {
					t.Fatalf("answer's sources = %+v", got)
				}
			}
			if len(provider.received) != 2 {
				t.Fatalf("sent %d requests", len(provider.received))
			}
			for _, sent := range append(provider.received, screen.seen...) {
				for _, row := range sent.Messages {
					if row.SourceContext != nil || row.WorkerSummary != nil && row.WorkerSummary.SourceContext != nil {
						t.Fatalf("request carries source locations: %+v", row)
					}
				}
			}
			if req.Messages[0].SourceContext == nil || req.Messages[1].WorkerSummary.SourceContext == nil {
				t.Fatal("sending changed the caller's rows")
			}
		})
	}
}
