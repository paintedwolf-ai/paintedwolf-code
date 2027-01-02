package promptloop

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPythonToolResultStampsReadDeliveryHandles(t *testing.T) {
	var st promptLoopTurnState
	st.noteDeliveryCoverage([]tools.SourceDeliveryTag{
		{Handle: "read#16", Coverage: "src/app.go:8-25"},
	})
	row := api.Message{
		Role:            api.MessageRoleTool,
		Content:         `{"exit_code":0,"stdout":"ok\n"}`,
		EvidenceHandles: []string{"read#16"},
		ToolResult: &api.ToolResult{
			Tool:    "python",
			Content: `{"exit_code":0,"stdout":"ok\n"}`,
		},
	}
	stamped := stampDeliveryRow(row, toolPresentation{}, "command#4", row.Content, &st)
	if !strings.HasPrefix(stamped.Content, "[read#16 src/app.go:8-25]\n[command#4]\n") {
		t.Fatalf("stamped python tool result = %q, want leading [read#16 src/app.go:8-25]\\n[command#4]\\n", stamped.Content)
	}
	if stamped.ToolResult == nil || stamped.ToolResult.Content != stamped.Content {
		t.Fatalf("ToolResult.Content out of sync: %+v", stamped.ToolResult)
	}
}
