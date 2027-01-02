package programtest

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

func (f *Fixture) recordCompletion(completion bgprocess.Completion) {
	f.mu.Lock()
	if f.completions == nil {
		f.completions = map[string]bgprocess.Completion{}
	}
	f.completions[completion.Handle] = completion
	f.mu.Unlock()
	if completion.ReleaseNotices != nil {
		completion.ReleaseNotices()
	}
}

// Completion is the reported end of the job with the handle.
func (f *Fixture) Completion(handle string) (bgprocess.Completion, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	completion, ok := f.completions[handle]
	return completion, ok
}

// RunToCompletion follows a continued call and reads the streams stored separately from its receipt.
func (f *Fixture) RunToCompletion(t testing.TB, source string) (command.ProgramOutcome, bool) {
	t.Helper()
	raw, err := f.Call(t, t.Context(), source)
	testutil.FailErr(t, "run program", err)
	var running command.RunningProgramResult
	continued := json.Unmarshal([]byte(raw), &running) == nil && running.State == api.CommandProgramStateRunning && running.Handle != ""
	if continued {
		_, _, err = f.Background.Lifecycle.Wait(t.Context(), f.Session, running.Handle)
		testutil.FailErr(t, "wait for continued program", err)
		receipt, err := f.Runtime.ReceiptResult(t.Context(), f.Session, running.ProgramID)
		testutil.FailErr(t, "read continued program receipt", err)
		raw = receipt.Result
	}
	var outcome command.ProgramOutcome
	testutil.FailErr(t, "decode program outcome", json.Unmarshal([]byte(raw), &outcome))
	if !continued {
		return outcome, false
	}
	if outcome.Refusal == nil {
		if completion, ok := f.Completion(running.Handle); ok && completion.ProgramStop.Code != "" && completion.ProgramStop.Feedback != "" {
			outcome.Refusal = &command.ProgramRefusal{
				Code:     completion.ProgramStop.Code,
				Feedback: completion.ProgramStop.Feedback,
			}
		}
	}
	output, err := f.Background.Output.ReadCommandOutput(t.Context(), f.Session, running.Handle, 0)
	testutil.FailErr(t, "read retained program output", err)
	var stdout, stderr strings.Builder
	for _, chunk := range output.Output.Chunks {
		switch chunk.Stream {
		case "stdout":
			stdout.WriteString(chunk.Text)
		case "stderr":
			stderr.WriteString(chunk.Text)
		}
	}
	outcome.Stdout, outcome.Stderr = stdout.String(), stderr.String()
	return outcome, true
}
