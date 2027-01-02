package loopwake

import (
	"strings"

	"github.com/lycaon/lycaon/internal/tools"
)

func rootSessionID(tctx tools.ToolContext) string {
	if root := strings.TrimSpace(tctx.Identity.ParentSessionID); root != "" {
		return root
	}
	return strings.TrimSpace(tctx.Identity.SessionID)
}
