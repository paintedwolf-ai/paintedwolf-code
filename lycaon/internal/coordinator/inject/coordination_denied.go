package inject

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/pkg/api"
)

// CoordinationDeniedMessagePrefix prefixes host system messages carrying a
// coordination-denied notice so dispatch and tests inspect typed message identity.
const CoordinationDeniedMessagePrefix = "host-coordination-denied-"

// CoordinationDeniedMessageID encodes the pending denial occurrence ID on the
// rendered host system message. Request binding occurs at final dispatch.
func CoordinationDeniedMessageID(occurrenceID string) string {
	return CoordinationDeniedMessagePrefix + strings.TrimSpace(occurrenceID)
}

// CoordinationDeniedOccurrenceID extracts the occurrence ID from a final
// request's host coordination-denied system message, if present.
func CoordinationDeniedOccurrenceID(messages []api.Message) (string, bool) {
	for _, m := range messages {
		if m.Role != api.MessageRoleSystem || m.Origin != api.MessageOriginHost {
			continue
		}
		if id, ok := strings.CutPrefix(m.ID, CoordinationDeniedMessagePrefix); ok {
			if id = strings.TrimSpace(id); id != "" {
				return id, true
			}
		}
	}
	return "", false
}

// CoordinationDeniedNotice carries host facts for a coordinator when a records
// deny rule on coordination is observed while workers are open.
type CoordinationDeniedNotice struct {
	RuleName       string
	RuleScope      string
	RunningWorkers int
	OpenWorkers    int
}

// RenderCoordinationDeniedBlock renders the coordinator host notice through the
// inject.coordination_denied anchor.
func RenderCoordinationDeniedBlock(ctx context.Context, renderer *prompts.InjectRenderer, sessionID string, notice CoordinationDeniedNotice) string {
	if renderer == nil || strings.TrimSpace(notice.RuleName) == "" {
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
