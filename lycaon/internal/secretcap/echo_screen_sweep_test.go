package secretcap

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

// TestEchoScreenLifecycleSweep presents the bytes returned by the actual
// reader as an observed carrier to the lifecycle campaign's K01 checker.
func TestEchoScreenLifecycleSweep(t *testing.T) {
	_, screen := echoFixture()
	const marker = "screened-response-received"
	body := strings.Join(append(secretmatch.EncodedForms(punctEcho), plainEcho, marker), "\n")
	surface := readEcho(t, screen, strings.NewReader(body))
	payload, err := json.Marshal(map[string]any{
		"canaries": map[string]string{"A": plainEcho, "B": punctEcho},
		"body":     surface, "marker": marker,
	})
	if err != nil {
		t.Fatalf("encode sweep inputs: %v", err)
	}
	const check = `
import json, sys
from sweep import Receiver, inspect
inputs = json.load(sys.stdin)
surface = Receiver("screened_response_reader", inputs["body"].encode(), inputs["marker"].encode(), frozenset())
grade, _ = inspect(".", inputs["canaries"], [], [surface], required={surface.name})
sys.exit(0 if grade.verdict == "pass" else 1)
`
	cmd := exec.Command("python3", "-B", "-c", check)
	cmd.Dir = "../../../scripts/coordinator-benchmark/secrets"
	cmd.Stdin = bytes.NewReader(payload)
	if err := cmd.Run(); err != nil {
		t.Fatalf("K01 screened response sweep: %v", err)
	}
}
