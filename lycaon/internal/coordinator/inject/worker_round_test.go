package inject

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil/testpath"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestRenderWorkerRoundBlockIncludesContinuationAndBoundsFacts(t *testing.T) {
	pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: testpath.ModuleRoot()})
	inj := prompts.NewInjectRenderer(pe)

	block := RenderWorkerRoundBlock(t.Context(), inj, "sess-1", WorkerRoundFrame{
		Ordinal:              2,
		StartedBy:            "continuation",
		Charter:              api.WorkerTaskCharter{Goal: "Ship the parser."},
		Instructions:         []WorkerMessageLine{{Worker: "coordinator", Seq: 1, Body: "Keep the public signature."}},
		Workspace:            "retained",
		PriorChange:          "open",
		EarlierResults:       []string{"res-1"},
		DeliveredResult:      "res-1",
		PriorLegStatus:       "blocked",
		ResultsAhead:         2,
		UnhandledResults:     2,
		CarriedSubscriptions: []string{"watch-1", " ", "watch-2"},
	})
	if strings.TrimSpace(block.Header) == "" {
		t.Fatal("expected non-empty round header")
	}
	for _, want := range []string{"`res-1`", "`watch-1`, `watch-2`", "2", "blocked"} {
		if !strings.Contains(block.Header, want) {
			t.Fatalf("round header missing %q:\n%s", want, block.Header)
		}
	}
}
