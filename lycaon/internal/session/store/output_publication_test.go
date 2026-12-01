package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
)

func TestRetryStagingOriginalModelOutput(t *testing.T) {
	// An injected system-wide shortage latches the process controller. Give that
	// state the same lifetime as this fixture.
	const child = "LYCAON_TEST_OUTPUT_STAGING_FAULTS"
	if os.Getenv(child) != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRetryStagingOriginalModelOutput$", "-test.v")
		cmd.Env = append(os.Environ(), child+"=1")
		log, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("output staging child: %v\n%s", err, log)
		}
		t.Logf("%s", log)
		return
	}

	for _, tc := range []struct {
		name    string
		cause   error
		recover bool
		calls   int
	}{
		{"recover process limit", syscall.EMFILE, true, 3}, {"system limit", syscall.ENFILE, false, 3}, {"other storage failure", syscall.EACCES, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := ModelOutput{ID: "first", Content: "original response"}
			calls := 0
			output, err := publishModelOutput(context.Background(), input, func(_ context.Context, v ModelOutput) (ModelOutput, error) {
				calls++
				if v != input {
					t.Fatal("response identity changed")
				}
				if tc.recover && calls == 3 {
					return v, nil
				}
				return ModelOutput{}, &outputStagingError{fmt.Errorf("private/path: %w", tc.cause)}
			})
			if calls != tc.calls {
				t.Fatalf("calls = %d", calls)
			}
			if tc.recover {
				if err != nil || output != input {
					t.Fatalf("failed to publish: %v", err)
				}
			} else if !errors.Is(err, tc.cause) || strings.Contains(err.Error(), "private/path") {
				t.Fatalf("incorrect failure: %v", err)
			}
		})
	}
}
