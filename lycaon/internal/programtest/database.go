package programtest

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

// RequirePathRefusal requires a terminal command receipt and record where execution stopped.
func RequirePathRefusal(t *testing.T, script, raw string, err error, expected string) {
	t.Helper()
	testutil.FailErr(t, "settle protected operand", err)
	var out command.ProgramOutcome
	testutil.FailErr(t, "decode protected operand", json.Unmarshal([]byte(raw), &out))
	if out.ProgramID == "" || out.Status == 0 || expected != out.StopCode || out.Stdout != "" || out.CompletedEffects != 0 || out.UncertainEffects != 0 || out.NativeGaps != 0 {
		t.Errorf("protected operand %s wanted %s, received status=%d stop=%s completed=%d uncertain=%d gaps=%d", script, expected, out.Status, out.StopCode, out.CompletedEffects, out.UncertainEffects, out.NativeGaps)
	}
	t.Logf("operand %s status=%d stop=%s children=%d", strings.Fields(script)[0], out.Status, out.StopCode, out.ExecutedChildren)
}

// PythonHeader returns the connection lines that every Python example of the
// text opens with, or nothing without an example.
func PythonHeader(t *testing.T, text string) string {
	t.Helper()
	var header string
	for i, block := range CodeBlocks(t, text)["python"] {
		opening, _, ok := strings.Cut(block, "\n    ")
		if !ok || i > 0 && opening != header {
			t.Fatal("expected the same executable Python connection in every example")
		}
		header = opening
	}
	return header
}

// CodeBlocks returns the text's fenced code by language.
func CodeBlocks(t *testing.T, text string) map[string][]string {
	t.Helper()
	blocks := map[string][]string{}
	for i, body := range strings.Split(text, "```") {
		if i%2 == 0 {
			continue
		}
		lang, code, ok := strings.Cut(body, "\n")
		if !ok || strings.TrimSpace(code) == "" {
			t.Fatal("empty code block")
		}
		blocks[lang] = append(blocks[lang], code)
	}
	return blocks
}
