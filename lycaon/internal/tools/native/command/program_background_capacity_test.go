package command_test

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestRefusedBackgroundJobStopsProgramWithRealRegistry(t *testing.T) {
	registry := bgprocess.NewRegistry(bgprocess.Config{MaxBackground: 2}, bgprocess.Hooks{})
	t.Cleanup(func() { _ = registry.Lifecycle.Close(context.Background()) })

	f := programtest.New(t, programtest.Options{Background: registry})
	started := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	// Occupy one of the two background slots before the program runs, leaving one free place.
	_, err := registry.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
		SessionID:     f.Session,
		RootSessionID: f.Session,
		ProjectID:     f.Project,
		CommandLine:   "existing-job",
		OriginTool:    "command",
		ToolCallID:    "prior-call",
		Run: func(ctx context.Context, _, _ io.Writer) (bgprocess.ProgramJobResult, error) {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
			}
			return bgprocess.ProgramJobResult{ExitCode: 0}, nil
		},
	})
	testutil.FailErr(t, "start prior live job", err)
	<-started

	out, callErr := f.CallArgs(t, t.Context(), map[string]any{
		"command": `sleep 60 & sleep 30 & echo "$!"`,
	})
	reject := toolrejection.AsToolReject(callErr)
	if reject == nil || reject.Code != policycode.BackgroundCapReached {
		t.Fatalf("callErr = %v (reject=%+v), out = %q, want %s", callErr, reject, out, policycode.BackgroundCapReached)
	}
	if strings.Contains(out, `"status":0`) {
		t.Fatalf("refused background job returned status 0: %s", out)
	}
	notStarted, _ := reject.Data["not_started_count"].(int)
	firstUnstarted, _ := reject.Data["first_not_started"].(string)
	if notStarted < 2 || !strings.Contains(firstUnstarted, "sleep 30") {
		t.Fatalf("reject.Data = %#v, want sleep 30 and echo named as not started", reject.Data)
	}
}
