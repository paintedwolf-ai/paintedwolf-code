package inject

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/prompts"
)

// TurnStateInjectInput carries variables for inject.turn_state.
type TurnStateInjectInput struct {
	Reader           prompts.Reader
	ProgressSnapshot string
	ProgressMissing  bool
	VerifyRequired   bool
	// Workers is the bounded roster, one map per worker, and WorkersOmitted
	// how many workers it left out.
	Workers        []map[string]any
	WorkersOmitted int
}

// RenderTurnStateBlock renders dynamic turn-state guidance.
func RenderTurnStateBlock(ctx context.Context, renderer *prompts.InjectRenderer, sessionID string, in TurnStateInjectInput) (string, error) {
	if renderer == nil {
		return "", fmt.Errorf("inject renderer not configured")
	}
	reader := in.Reader
	if !reader.Valid() {
		return "", fmt.Errorf("turn-state inject requires a valid reader")
	}
	occ := map[string]any{
		"progress_snapshot": in.ProgressSnapshot,
		"progress_missing":  in.ProgressMissing,
		"verify_required":   in.VerifyRequired,
		"workers":           in.Workers,
		"workers_omitted":   in.WorkersOmitted,
	}
	// Each state present on the roster gates the guidance for it, and each
	// result's admitted operations gate the result-action tools offered.
	for _, w := range in.Workers {
		state, _ := w["state"].(string)
		if state != "" {
			occ["workers_"+state] = true
		}
		if rawOps, hasOps := w["result_ops"]; hasOps {
			for _, op := range stringSlice(rawOps) {
				switch op {
				case "preview":
					occ["result_admits_preview"] = true
					occ["has_admitted_result_changes"] = true
				case "promote":
					occ["result_admits_promote"] = true
					occ["has_admitted_result_changes"] = true
				case "reject":
					occ["result_admits_reject"] = true
					occ["has_admitted_result_changes"] = true
				case "shelve":
					occ["result_admits_shelve"] = true
					occ["has_admitted_result_changes"] = true
				}
			}
		} else if state == "delivered" {
			occ["result_admits_preview"] = true
			occ["result_admits_promote"] = true
			occ["result_admits_reject"] = true
			occ["result_admits_shelve"] = true
			occ["has_admitted_result_changes"] = true
		}
	}
	block, err := anchor.RenderInformWithReader(ctx, anchor.InjectTurnState, anchor.MatchContext{
		Surface:   "coordinator",
		SessionID: sessionID,
	}, renderer, reader, occ)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(block), nil
}

func stringSlice(raw any) []string {
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}
