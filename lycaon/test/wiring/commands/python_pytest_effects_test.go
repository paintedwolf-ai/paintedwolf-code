package commands

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/test/wiring"
)

// A test run reports the files it left behind, in the project or in scratch,
// and nothing when it only read or its changes were discarded.
func TestPytestReportsWhatItChanged(t *testing.T) {
	run, _ := newSecretSinkRun(t)
	requirePythonHTTPRuntime(t, run)
	run.seed(t, "data.txt", "v1")
	session := &commandProgramSession{h: run.h, session: run.session, dir: run.dir}
	for i, tc := range []struct {
		name, body      string
		status, effects int
		saved           bool
	}{
		{name: "reads", body: "    assert open('data.txt').read() == 'v1'\n"},
		{name: "writes", body: "    open('writes.txt', 'w').write('x')\n", effects: 1, saved: true},
		{name: "discarded", body: "    open('discarded.txt', 'w').write('x')\n    assert False\n", status: 1},
		{name: "scratch", body: "    open(os.environ['scratch'] + '/left.txt', 'w').write('x')\n    assert False\n", status: 1, effects: 1},
	} {
		run.seed(t, "test_"+tc.name+".py", "import os\ndef test_it():\n"+tc.body)
		run.script.Steps = append(run.script.Steps, wiring.CitableStep{Command: "PYTHONDONTWRITEBYTECODE=1 pytest -q -p no:cacheprovider test_" + tc.name + ".py"})
		promptAnsweringCards(t, session, "run the "+tc.name+" test")
		got := session.outcome(t, "call-"+string(rune('b'+i)))
		if got.Status != tc.status || got.CompletedEffects != tc.effects || got.UncertainEffects != 0 {
			t.Errorf("%s: status %d completed %d uncertain %d, want status %d completed %d", tc.name, got.Status, got.CompletedEffects, got.UncertainEffects, tc.status, tc.effects)
		}
		if _, err := os.Stat(filepath.Join(run.dir, tc.name+".txt")); (err == nil) != tc.saved {
			t.Errorf("%s: file saved = %t, want %t", tc.name, err == nil, tc.saved)
		}
	}
}
