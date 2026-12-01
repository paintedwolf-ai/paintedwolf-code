package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"syscall"
	"testing"
)

func TestRetryStagingOriginalModelOutput(t *testing.T) {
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
