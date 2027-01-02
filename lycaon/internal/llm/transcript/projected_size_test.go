package transcript

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

// The size a caller fits a message to is the size the request gives it.
func TestProjectedBytesIsTheLengthInTheRequest(t *testing.T) {
	messages := append(toolResultMessages(),
		api.Message{
			Role: api.MessageRoleTool, Content: "page", Origin: api.MessageOriginRetrieval,
			ToolResult: &api.ToolResult{Tool: "web_fetch", Outcome: api.ToolResultOutcomeCompleted, Feedback: []api.ToolFeedback{{Code: "TOOL_OUTPUT_TRUNCATED"}}},
		},
		api.Message{
			Role: api.MessageRoleUser, Content: "one\n\ntwo", Origin: api.MessageOriginHost, Visibility: api.MessageVisibilityInternal,
			ContentParts: []api.MessageContentPart{
				{Content: "one", Origin: api.MessageOriginHost, Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted},
				{Content: "two", Origin: api.MessageOriginTool, Source: "command_stdout"},
			},
		},
		api.Message{
			Role: api.MessageRoleUser, Content: strings.Repeat("\x01", 40), Origin: api.MessageOriginHost,
			Authority: api.ContentAuthoritySystem, Visibility: api.MessageVisibilityInternal,
		},
	)
	// A request that already carries the notice adds nothing to the message measured.
	notice := contentAuthorityNoticeMessage(AudienceUtility)
	for i, msg := range messages {
		request := Project([]api.Message{notice, msg})
		want := len(request[len(request)-1].Content)
		if got := ProjectedBytes(msg); got != want {
			t.Errorf("message %d (%s): measured %d bytes, the request holds %d", i, msg.Role, got, want)
		}
		if !ProjectsWithin(msg, want) || ProjectsWithin(msg, want-1) {
			t.Errorf("message %d (%s): %d bytes is not its exact limit", i, msg.Role, want)
		}
	}
}
