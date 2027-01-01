package oarproducers

import (
	"context"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/rowsecrets"
	"github.com/lycaon/lycaon/pkg/api"
)

// RowSecretStates crosses how many columns got a reference and how many a mask.
func RowSecretStates() []rowsecrets.Found {
	references, masks := []string{"notes.text", "workers.brief"}, []string{"shared_findings.body", "workers.brief"}
	var states []rowsecrets.Found
	for r := range len(references) + 1 {
		for m := range len(masks) + 1 {
			if r+m > 0 {
				states = append(states, rowsecrets.Found{References: references[:r], Masked: masks[:m]})
			}
		}
	}
	return states
}

// runRowSecrets raises the secret values that a call's rows lost.
func (h *Harness) runRowSecrets(ctx context.Context, sess *api.Session, cell AuthCell, emit func(FiredOutcome)) {
	for _, tool := range []string{"command", "python"} {
		if !slices.Contains(cell.Auth.Offered, tool) {
			continue
		}
		for _, found := range RowSecretStates() {
			_ = h.takeAdvisories()
			_, _ = h.Policy.AfterTool(ctx, sess, tool, nil, "ok", 1, guidance.ToolResultFacts{}.WithRowSecrets(found))
			h.EvalCount++
			h.drainAdvisoriesTo(emit, oar.AnchorToolPost, fmt.Sprintf("tool.post_invoke/%s:%s:%d references, %d masks", policycode.RowSecretReplaced, tool, len(found.References), len(found.Masked)), cell, true)
		}
	}
}
