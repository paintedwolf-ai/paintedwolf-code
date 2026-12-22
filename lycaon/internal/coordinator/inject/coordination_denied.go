package inject

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/prompts"
)

// CoordinationDeniedNotice carries host facts for a coordinator when a records
// deny rule on coordination is active while workers remain open.
type CoordinationDeniedNotice struct {
	RuleName       string
	RuleScope      string
	RunningWorkers int
	OpenWorkers    int
}

// RenderCoordinationDeniedBlock renders the coordinator host notice through the
// inject.coordination_denied anchor.
func RenderCoordinationDeniedBlock(ctx context.Context, renderer *prompts.InjectRenderer, sessionID string, notice CoordinationDeniedNotice) string {
	if renderer == nil || strings.TrimSpace(notice.RuleName) == "" || (notice.RunningWorkers <= 0 && notice.OpenWorkers <= 0) {
		return ""
	}
	vars := map[string]any{
		"rule_name":       strings.TrimSpace(notice.RuleName),
		"rule_scope":      strings.TrimSpace(notice.RuleScope),
		"running_workers": notice.RunningWorkers,
		"open_workers":    notice.OpenWorkers,
	}
	block, err := anchor.RenderInform(ctx, anchor.InjectCoordinationDenied, anchor.MatchContext{
		Surface:   "coordinator",
		SessionID: sessionID,
	}, renderer, vars)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(block)
}
