package command_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A pipeline whose stages are each refused reports the refusal its leftmost
// stage receives on its own, on every run, whichever stage the scheduler
// reaches first. Rejection codes are public vocabulary and must not depend on
// goroutine order.
func TestAskPipelineRefusalCodeIsTheLeftmostStagesOwn(t *testing.T) {
	f := newAskComposedFixture(t)
	testutil.FailErr(t, "mkdir src", os.MkdirAll(filepath.Join(f.Dir, "src"), 0o755))
	testutil.FailErr(t, "write notes.txt", os.WriteFile(filepath.Join(f.Dir, "src", "notes.txt"), []byte("alpha\n"), 0o644))

	stages := []string{"external -- /bin/echo outside", "tee src/out.txt", "mkdir src/newdir", "rm src/notes.txt"}
	alone := map[string]string{}
	for _, stage := range stages {
		raw, err := f.Call(t, t.Context(), stage)
		testutil.FailErr(t, "run refused stage "+stage, err)
		out := decodeOutcome(t, raw)
		if out.Refusal == nil {
			t.Fatalf("%s: not refused in Ask: %+v", stage, out)
		}
		alone[stage] = out.Refusal.Code
	}
	const runs = 8
	for _, left := range stages {
		for _, right := range stages {
			if alone[left] == alone[right] {
				continue
			}
			program := left + " | " + right
			for range runs {
				raw, err := f.Call(t, t.Context(), program)
				testutil.FailErr(t, "run "+program, err)
				out := decodeOutcome(t, raw)
				if out.Refusal == nil || out.Refusal.Code != alone[left] {
					t.Fatalf("%s: refusal = %+v, want the leftmost stage's %s", program, out.Refusal, alone[left])
				}
			}
		}
	}
	for _, path := range []string{"src/out.txt", "src/newdir"} {
		if _, err := os.Stat(filepath.Join(f.Dir, path)); !os.IsNotExist(err) {
			t.Fatalf("refused stage wrote %s: %v", path, err)
		}
	}
	if _, err := os.Stat(filepath.Join(f.Dir, "src", "notes.txt")); err != nil {
		t.Fatalf("refused stage removed notes.txt: %v", err)
	}
}
