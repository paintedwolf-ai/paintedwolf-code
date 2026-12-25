package main

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestContributionChecksRequireEveryOutputWithoutRepairingDrift(t *testing.T) {
	t.Parallel()
	invoke := func(args []string) error {
		return run(flag.NewFlagSet(t.Name(), flag.ContinueOnError), args)
	}
	dir := filepath.Join(t.TempDir(), "generated")
	var args []string
	for _, name := range []string{"out-ts", "out-reserved-ts", "out-shell-ts"} {
		args = append(args, "--"+name, filepath.Join(dir, name+".ts"))
	}
	check := append([]string{"--check"}, args...)
	if err := invoke(args[:len(args)-2]); err == nil {
		t.Fatal("accepted incomplete output selection")
	}
	testutil.FailErr(t, "generate", invoke(args))
	testutil.FailErr(t, "validate all outputs", invoke(check))
	for i := 1; i < len(args); i += 2 {
		path := args[i]
		original, err := os.ReadFile(path)
		testutil.FailErr(t, "read generated output", err)
		testutil.FailErr(t, "truncate output", os.Truncate(path, 0))
		if err := invoke(check); err == nil {
			t.Fatalf("accepted stale %s", path)
		}
		info, err := os.Stat(path)
		testutil.FailErr(t, "stat stale output", err)
		if info.Size() != 0 {
			t.Fatalf("check modified %s", path)
		}
		testutil.FailErr(t, "regenerate", invoke(args))
		restored, err := os.ReadFile(path)
		testutil.FailErr(t, "read repaired output", err)
		if len(original) == 0 || !bytes.Equal(original, restored) {
			t.Fatalf("generation did not restore %s", path)
		}
	}
}
