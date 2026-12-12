package prompts_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRenderPersonaUnknownAgent(t *testing.T) {
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	reader, err := prompts.DeclaredReader(nil, "implement")
	if err != nil {
		t.Fatalf("DeclaredReader: %v", err)
	}
	_, err = prompts.RenderPersona(context.Background(), engine, "not-a-worker", reader, nil)
	if err == nil {
		t.Fatal("expected error")
	}
}

// The process steps a persona exposes are the numbered list its render shows,
// for every agent the persona contract declares.
func TestPersonaProcessStepsAreTheRenderedList(t *testing.T) {
	eff, err := extpacks.CatalogForConsumers()
	testutil.FailErr(t, "catalog", err)
	contract, err := prompts.LoadPersonaContractWithCatalog(eff)
	testutil.FailErr(t, "persona contract", err)
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	for id := range contract.Agents {
		reader, err := prompts.DeclaredReader(eff, id)
		testutil.FailErr(t, "DeclaredReader "+id, err)
		body, err := prompts.RenderPersona(context.Background(), engine, id, reader, nil)
		testutil.FailErr(t, "RenderPersona "+id, err)
		steps, err := prompts.PersonaProcessSteps(engine, id, reader)
		testutil.FailErr(t, "PersonaProcessSteps "+id, err)
		var list []string
		for i, step := range steps {
			list = append(list, fmt.Sprintf("%d. %s", i+1, step))
		}
		if !strings.Contains(body, strings.Join(list, "\n")) {
			t.Errorf("%s: process steps %q are not the rendered list", id, steps)
		}
	}
	if _, err := prompts.PersonaProcessSteps(engine, "not-a-worker", prompts.Reader{}); err == nil {
		t.Error("unknown agent: want error")
	}
	if _, err := prompts.PersonaProcessSteps(nil, "implementer", prompts.Reader{}); err == nil {
		t.Error("no engine: want error")
	}
}
