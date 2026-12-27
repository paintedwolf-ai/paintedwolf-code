package command_test

import (
	"context"
	"encoding/json"
	"io"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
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
		ProjectID:     "project",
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
	testutil.FailErr(t, "call command", callErr)

	var receipt struct {
		Status   int    `json:"status"`
		StopCode string `json:"stop_code"`
		Stdout   string `json:"stdout"`
		Refusal  *struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"refusal"`
	}
	testutil.FailErr(t, "decode program receipt", json.Unmarshal([]byte(out), &receipt))
	if receipt.Status != 2 || receipt.StopCode != policycode.BackgroundCapReached.String() {
		t.Fatalf("status=%d stop_code=%q, want 2 and %s (out=%s)", receipt.Status, receipt.StopCode, policycode.BackgroundCapReached, out)
	}
	if receipt.Stdout != "" {
		t.Fatalf("stdout = %q, want empty (echo must not run after refused job)", receipt.Stdout)
	}
	if receipt.Refusal == nil || receipt.Refusal.Code != policycode.BackgroundCapReached.String() {
		t.Fatalf("refusal = %+v, want %s", receipt.Refusal, policycode.BackgroundCapReached)
	}
	if unstarted, _ := receipt.Refusal.Details["program_unstarted"].(float64); unstarted != 2 {
		t.Fatalf("program_unstarted = %v, want 2 (sleep 30 and echo)", receipt.Refusal.Details["program_unstarted"])
	}
	if first, _ := receipt.Refusal.Details["program_unstarted_first"].(string); first != "sleep 30" {
		t.Fatalf("program_unstarted_first = %q, want %q", first, "sleep 30")
	}
}
