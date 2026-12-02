package commands

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// The marker observes the retained result of this invocation. The bytes
// include its transcript, stored receipts and files published to the guest.
func checkGuestLifecycleSweep(t *testing.T, value, marker string, retained []byte) {
	t.Helper()
	input, err := json.Marshal(map[string]any{"value": value, "marker": marker, "surface": retained})
	testutil.FailErr(t, "prepare K01 inputs", err)
	const check = `
import base64, json, sys
from sweep import Receiver, inspect
inputs = json.load(sys.stdin)
observed = Receiver("guest_retained", base64.b64decode(inputs["surface"]), inputs["marker"].encode(), frozenset())
grade, _ = inspect(".", {"managed": inputs["value"]}, [], [observed], required={observed.name})
sys.exit(0 if grade.verdict == "pass" else 1)
`
	cmd := exec.CommandContext(t.Context(), "python3", "-B", "-c", check)
	cmd.Dir = "../../../../scripts/coordinator-benchmark/secrets"
	cmd.Stdin = bytes.NewReader(input)
	if err := cmd.Run(); err != nil {
		t.Fatalf("K01 retained-surface sweep: %v", err)
	}
}
