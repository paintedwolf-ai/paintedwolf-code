//go:build unix

package command_test

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// However a command waits for its jobs, its result shows the end of a job exactly
// when it holds all of the job's output or the call that reads it. That stays
// true when the command cuts its own output, and with more than fits.
func TestAnEndIsShownOnlyWithTheJobsOutput(t *testing.T) {
	waits := map[string]string{
		"by handle":       "a=$!; wait $a",
		"all":             "wait",
		"next":            "wait -n",
		"by number":       "wait %1",
		"in a function":   "f() { wait; }; f",
		"in substitution": "x=$(wait $!)",
		"cut output":      "wait; external -- /bin/sh -c 'yes line | head -n 200000'",
	}
	outputs := map[string]int{"nothing": 0, "a line": 1, "more than a report": bgprocess.ReportedOutputBytes/8 + 1}
	for _, wait := range slices.Sorted(maps.Keys(waits)) {
		for _, size := range slices.Sorted(maps.Keys(outputs)) {
			for _, readable := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s, %s, readable %t", wait, size, readable), func(t *testing.T) {
					f := newProgramFixture(t)
					call := offerRecords(t, f, readable)
					lines := outputs[size]
					out, err := f.call(t, t.Context(), fmt.Sprintf("external -- /bin/sh -c 'i=0; while test $i -lt %d; do echo line-$((100+i)); i=$((i+1)); done; exit 3' &\n%s", lines, waits[wait]))
					testutil.FailErr(t, "wait for the job", err)
					checkShownEnds(t, f, call, decodeOutcome(t, out), lines)
				})
			}
		}
	}
}

// Many jobs share the room of one result. What does not fit is counted and stays
// owed.
func TestManyEndedJobsFitOneResult(t *testing.T) {
	f := newProgramFixture(t)
	call := offerRecords(t, f, true)
	const jobs = 60
	out, err := f.call(t, t.Context(), fmt.Sprintf("for i in $(seq %d); do external -- /bin/sh -c 'yes line-100 | head -n 300' & done\nwait", jobs))
	testutil.FailErr(t, "wait for the jobs", err)
	outcome := decodeOutcome(t, out)
	checkShownEnds(t, f, call, outcome, 300)
	encoded, err := literaljson.Marshal(outcome.EndedJobs)
	testutil.FailErr(t, "encode the ended jobs", err)
	if len(outcome.EndedJobs) == 0 || len(outcome.EndedJobs)+outcome.OmittedEndedJobs != jobs || len(encoded) > command.CommandOutputBudget(smallContext) {
		t.Fatalf("%d jobs told in %d bytes and %d omitted, want all %d within the result", len(outcome.EndedJobs), len(encoded), outcome.OmittedEndedJobs, jobs)
	}
}

const smallContext = 16384

// offerRecords lets the model of f query the session records, or not.
func offerRecords(t *testing.T, f *programFixture, readable bool) *tools.ToolInvocationOut {
	t.Helper()
	call := &tools.ToolInvocationOut{}
	f.Configure = func(tc *tools.ToolContext) {
		tc.Effects.Out, tc.Host.ModelContextWindow = call, smallContext
		if readable {
			tc.Turn.TurnOfferedToolNames = []string{"command"}
			tc.Turn.TurnOfferedToolSchemas = promptstest.ProjectedToolSchemas(t, "command")
			tc.Turn.TurnPrograms = promptstest.DatabasePrograms(recordrelations.Reach{}, map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true}})
		}
	}
	return call
}

func checkShownEnds(t *testing.T, f *programFixture, call *tools.ToolInvocationOut, outcome command.ProgramOutcome, lines int) {
	t.Helper()
	told := map[string]bool{}
	for _, job := range outcome.EndedJobs {
		_, ended := f.Completion(job.Handle)
		whole := strings.Count(job.Report, "line-") == lines
		read := len(job.NextCalls) == 1 && strings.Contains(fmt.Sprint(job.NextCalls[0].Args), job.Handle)
		if !ended || !whole && !read {
			t.Errorf("job %s (ended %t) is told without its output or the place of it: %+v", job.Handle, ended, job)
		}
		told[owedresults.KindProcess.End(job.Handle).SourceID] = true
	}
	shown := map[string]bool{}
	for _, end := range call.ShownEnds {
		shown[end.SourceID] = true
	}
	if !maps.Equal(told, shown) {
		t.Errorf("shown ends %v, want those of the told jobs %v", shown, told)
	}
	jobs := f.Background.LedgerJobs(f.Session)
	if len(outcome.EndedJobs)+outcome.OmittedEndedJobs != len(jobs) {
		t.Errorf("%d jobs told and %d omitted, want all %d that the command waited for", len(outcome.EndedJobs), outcome.OmittedEndedJobs, len(jobs))
	}
	for _, job := range jobs {
		if !told[job.Handle] && outcome.OmittedEndedJobs == 0 && lines*9 <= bgprocess.ReportedOutputBytes {
			t.Errorf("job %s has a short output that is not told", job.Handle)
		}
	}
}
