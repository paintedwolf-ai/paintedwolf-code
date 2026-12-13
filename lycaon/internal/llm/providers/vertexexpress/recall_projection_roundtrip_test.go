package vertexexpress

import (
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestVertexExpressRejectsDuplicateToolCallKeysBeforeLossyDecode(t *testing.T) {
	raw := `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"recall","args":{"record":{"view":"source.history","params":{"mode":"lines","mode":"diff"}}}}}]}}]}`
	var resp vertexExpressResponse
	testutil.FailErr(t, "unmarshal vertex response", json.Unmarshal([]byte(raw), &resp))
	comp := mapVertexExpressResponse(&resp)
	if comp == nil || len(comp.ToolCalls) != 1 {
		t.Fatalf("unexpected completion: %+v", comp)
	}
	if !comp.ToolCalls[0].ArgsMalformed || comp.ToolCalls[0].Args != nil {
		t.Fatalf("vertexexpress accepted duplicate JSON keys: %+v", comp.ToolCalls[0])
	}
}
