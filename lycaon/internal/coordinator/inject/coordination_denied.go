package inject

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/prompts"
)

// CoordinationDeniedMessagePrefix prefixes host system messages carrying a
// coordination-denied notice so callers and tests inspect typed message identity.
const CoordinationDeniedMessagePrefix = "host-coordination-denied-"

// CoordinationDeniedMessageID encodes occurrence and request membership on the
// delivered host system message.
func CoordinationDeniedMessageID(occurrenceID, requestID string) string {
	return CoordinationDeniedMessagePrefix + strings.TrimSpace(occurrenceID) + ":" + strings.TrimSpace(requestID)
}

// ParseCoordinationDeniedMessageID extracts (occurrenceID, requestID) from a
// coordination-denied host system message ID.
func ParseCoordinationDeniedMessageID(id string) (occurrenceID, requestID string, ok bool) {
	rest, found := strings.CutPrefix(id, CoordinationDeniedMessagePrefix)
	if !found {
		return "", "", false
	}
	occ, req, sep := strings.Cut(rest, ":")
	if !sep || occ == "" || req == "" {
		return "", "", false
	}
	return occ, req, true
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
