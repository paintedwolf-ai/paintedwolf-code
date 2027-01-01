package opengrep

import (
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestInvocationUsesCallerBudgetForEveryAnalysisMode(t *testing.T) {
	for _, mode := range []Mode{Intraprocedural, Intrafile} {
		for _, budget := range []struct {
			file    time.Duration
			seconds string
		}{
			{0, "0"},
			{time.Millisecond, "1"},
			{30 * time.Second, "30"},
		} {
			t.Run(string(mode)+"/"+budget.file.String(), func(t *testing.T) {
				invocation := Invocation{Analysis: Analysis{Mode: mode}, Output: "/output.json", Rules: []string{"/rules.yaml"}, Targets: []string{"/source"}, Jobs: 2, FileTimeout: budget.file}
				args, err := invocation.Args()
				testutil.FailErr(t, "construct bounded invocation", err)
				separator := slices.Index(args, "--")
				for policy, want := range map[string]string{"--timeout": budget.seconds, "--max-target-bytes": "0"} {
					count := 0
					for index, arg := range args {
						if arg == policy {
							count++
							if index+1 >= len(args) || args[index+1] != want {
								t.Fatalf("engine %s is not the host's %s: %v", policy, want, args)
							}
						}
					}
					if count != 1 || separator < 0 || slices.Index(args, policy) > separator {
						t.Fatalf("expected one %s policy before target arguments: %v", policy, args)
					}
				}
				if scaled := slices.Contains(args, "--dynamic-timeout"); scaled != (budget.file > 0) {
					t.Fatalf("size-scaled budget = %v with file budget %s: %v", scaled, budget.file, args)
				}
			})
		}
	}
}

func TestInvocationRefusesNegativeFileBudget(t *testing.T) {
	_, err := (Invocation{Analysis: Analysis{Mode: Intrafile}, Output: "/output.json", Rules: []string{"/rules.yaml"}, Targets: []string{"/source"}, Jobs: 1, FileTimeout: -time.Second}).Args()
	if err == nil {
		t.Fatal("a negative file budget was accepted")
	}
}
