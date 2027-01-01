package bgprocess

import (
	"context"
	"io"
	"slices"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Of a command's writes only the first is a change beyond its output. So a wait
// for its end or for silence does not look again at every line.
func TestOnlyTheFirstWriteIsAChangeBeyondOutput(t *testing.T) {
	registry := NewRegistry(DefaultConfig(), Hooks{})
	t.Cleanup(func() { testutil.FailErr(t, "close", registry.Lifecycle.Close(context.WithoutCancel(t.Context()))) })
	var mu sync.Mutex
	var changes []bool
	registry.Output.SetChangedHook(t.Context(), func(_ string, beyondOutput bool) {
		mu.Lock()
		defer mu.Unlock()
		changes = append(changes, beyondOutput)
	})
	handle, err := registry.StartProgram(t.Context(), ProgramJobSpec{
		SessionID: "session", CommandLine: "make", Run: func(_ context.Context, stdout, _ io.Writer) (ProgramJobResult, error) {
			for range 3 {
				if _, err := io.WriteString(stdout, "line\n"); err != nil {
					return ProgramJobResult{ExitCode: 1}, err
				}
			}
			return ProgramJobResult{}, nil
		},
	})
	testutil.FailErr(t, "start", err)
	_, _, err = registry.Lifecycle.Wait(t.Context(), "session", handle)
	testutil.FailErr(t, "wait", err)
	testutil.WaitFor(t, "the end to be announced", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(changes) > 3 && changes[len(changes)-1]
	})
	mu.Lock()
	defer mu.Unlock()
	if want := []bool{true, false, false}; !slices.Equal(changes[:3], want) {
		t.Fatalf("changes = %v, want them to begin with %v", changes, want)
	}
}
