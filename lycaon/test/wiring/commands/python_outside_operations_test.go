package commands

import (
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func outsideAttempts(t *testing.T, out *api.ToolResult) int {
	t.Helper()
	count := 0
	for _, fb := range out.Feedback {
		if fb.Code != toolrejection.PythonPathOutsideFoldersCode {
			continue
		}
		n, ok := fb.Details["python_outside_attempts"].(float64)
		if !ok || n <= 0 || float64(int(n)) != n || count != 0 {
			t.Fatal("expected one outside advisory with a positive count")
		}
		count = int(n)
	}
	return count
}

func TestPythonOutsideOperationsCountEachReachedStageOnce(t *testing.T) {
	run, _ := pythonRecordSession(t)
	script := func(n int) string {
		return fmt.Sprintf(`import os
for i in range(%d):
    try: os.stat(%q)
    except FileNotFoundError: continue
    raise AssertionError("unmounted path reached")
print("checked", %d)`, n, "/"+uuid.NewString(), n)
	}
	var steps []wiring.CitableStep
	for _, n := range []int{0, 1, 3} {
		steps = append(steps, recordScript(script(n)))
		run.seed(t, fmt.Sprintf("test_probe%d.py", n), "def test_probe():\n    "+strings.ReplaceAll(script(n), "\n", "\n    ")+"\n")
	}
	command := func(n int) string { return fmt.Sprintf("pytest -q -s test_probe%d.py", n) }
	for _, n := range []int{0, 1, 3} {
		steps = append(steps, wiring.CitableStep{Command: command(n)})
	}
	steps = append(steps, wiring.CitableStep{Command: command(1) + " && " + command(3)})
	results := runRecordSteps(t, run, steps...)
	for start, tool := range map[int]string{0: "python", 3: "command"} {
		// Library discovery can add denials before the script runs.
		baseline := outsideAttempts(t, results[start])
		for i, n := range []int{0, 1, 3} {
			out := results[start+i]
			if !strings.Contains(out.Content, fmt.Sprintf("checked %d", n)) || outsideAttempts(t, out) != baseline+n {
				t.Fatalf("%s observed %d outside operations after %d explicit probes and %d ambient probes", tool, outsideAttempts(t, out), n, baseline)
			}
		}
	}
	combined := results[6]
	if !strings.Contains(combined.Content, "checked 1") || !strings.Contains(combined.Content, "checked 3") || outsideAttempts(t, combined) != outsideAttempts(t, results[4])+outsideAttempts(t, results[5]) {
		t.Error("the command did not retain both stages' operations")
	}
}
