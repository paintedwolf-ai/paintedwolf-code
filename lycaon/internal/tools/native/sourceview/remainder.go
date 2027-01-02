package sourceview

import (
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// ReportRemainder records the aside path where an earlier version stayed on
// disk when a save landed but the final unlink failed.
func ReportRemainder(tc tools.ToolContext, path, remainder string) {
	remainder = strings.TrimSpace(remainder)
	if remainder == "" || tc.Effects.Out == nil {
		return
	}
	display := strings.TrimSpace(path)
	if display == "" {
		display = remainder
	}
	details := map[string]any{
		"remainder_paths": []string{remainder},
	}
	tc.Effects.Out.WithLock(func(o *tools.ToolInvocationOut) {
		o.Facts = o.Facts.WithFeedback(policycode.SaveRemainderLeft, details, &api.FeedbackSubject{Kind: "path", ID: display})
	})
}
