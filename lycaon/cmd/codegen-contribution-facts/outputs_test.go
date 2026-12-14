package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestContributionChecksRequireEveryOutputWithoutRepairingDrift(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "generated")
	var args []string
	for _, flag := range []string{"out-ts", "out-reserved-ts", "out-shell-ts"} {
		args = append(args, "--"+flag, filepath.Join(dir, flag+".ts"))
	}
	check := append([]string{"--check"}, args...)
	if err := run(args[:len(args)-2]); err == nil {
		t.Fatal("accepted incomplete output selection")
	}
	testutil.FailErr(t, "generate", run(args))
	testutil.FailErr(t, "validate all outputs", run(check))
	for i := 1; i < len(args); i += 2 {
		path := args[i]
		original, err := os.ReadFile(path)
		testutil.FailErr(t, "read generated output", err)
		testutil.FailErr(t, "truncate output", os.Truncate(path, 0))
		if err := run(check); err == nil {
			t.Fatalf("accepted stale %s", path)
		}
		info, err := os.Stat(path)
		testutil.FailErr(t, "stat stale output", err)
		if info.Size() != 0 {
			t.Fatalf("check modified %s", path)
		}
		testutil.FailErr(t, "regenerate", run(args))
		restored, err := os.ReadFile(path)
		testutil.FailErr(t, "read repaired output", err)
		if len(original) == 0 || !bytes.Equal(original, restored) {
			t.Fatalf("generation did not restore %s", path)
		}
	}
}
