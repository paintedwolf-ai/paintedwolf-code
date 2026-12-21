package promptloop

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestHasTrailingStructuredRemedy_InconsistentKindAndPayload(t *testing.T) {
	t.Parallel()

	userIntent := api.Message{ID: "u-1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Do work"}

	cases := []struct {
		name string
		msg  api.Message
		want bool
	}{
		{
			name: "host kick without tool result classifies as remedy by kind",
			msg: api.Message{
				ID:         "k-1",
				Role:       api.MessageRoleUser,
				Origin:     api.MessageOriginHost,
				Visibility: api.MessageVisibilityInternal,
				Kind:       api.MessageKindHostKick,
			},
			want: true,
		},
		{
			name: "non-remedy host kind with inconsistent rejected tool result is not a remedy",
			msg: api.Message{
				ID:         "w-1",
				Role:       api.MessageRoleUser,
				Origin:     api.MessageOriginHost,
				Visibility: api.MessageVisibilityInternal,
				Kind:       api.MessageKindHostLoopWake,
				ToolResult: &api.ToolResult{Outcome: api.ToolResultOutcomeRejected},
			},
			want: false,
		},
		{
			name: "tool role with rejected tool result classifies as remedy",
			msg: api.Message{
				ID:         "t-1",
				Role:       api.MessageRoleTool,
				Origin:     api.MessageOriginTool,
				ToolResult: &api.ToolResult{Outcome: api.ToolResultOutcomeRejected},
			},
			want: true,
		},
		{
			name: "tool role with nil tool result and non-host origin is not a remedy even with kick kind",
			msg: api.Message{
				ID:     "t-2",
				Role:   api.MessageRoleTool,
				Origin: api.MessageOriginTool,
				Kind:   api.MessageKindHostKick,
			},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := hasTrailingStructuredRemedy([]api.Message{userIntent, tc.msg}, nil)
			if got != tc.want {
				t.Fatalf("hasTrailingStructuredRemedy = %v, want %v", got, tc.want)
			}
		})
	}
}
