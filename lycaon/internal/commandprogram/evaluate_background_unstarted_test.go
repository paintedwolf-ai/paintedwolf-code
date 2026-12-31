package commandprogram

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

type failingBeginRecorder struct {
	*unitRecorder
	onBackground func() error
}

func (r *failingBeginRecorder) BeginExecution(ctx context.Context, inv toolcontract.OperationInvocation, command string) error {
	if command == toolcontract.ConstructBackground && r.onBackground != nil {
		if err := r.onBackground(); err != nil {
			return err
		}
	}
	return r.unitRecorder.BeginExecution(ctx, inv, command)
}

type failingJobs struct {
	*fakeJobs
	startErr        error
	acceptedWithErr bool
	runAtStart      bool
}

func (j *failingJobs) StartJob(ctx context.Context, inv toolcontract.OperationInvocation, starts *StatementStarts, run func(context.Context, string, Streams) (toolcontract.ProducerResult, error)) (StartedJob, error) {
	if j.acceptedWithErr {
		started, err := j.fakeJobs.StartJob(ctx, inv, starts, run)
		if err != nil {
			return started, err
		}
		return started, j.startErr
	}
	if j.startErr != nil {
		return StartedJob{}, j.startErr
	}
	started, err := j.fakeJobs.StartJob(ctx, inv, starts, run)
	if err != nil {
		return started, err
	}
	if j.runAtStart {
		_, _ = run(ctx, started.Handle, Streams{})
	}
	return started, nil
}

func unstartedTexts(t *testing.T, source string, unstarted []UnstartedStatement) []string {
	t.Helper()
	out := make([]string, 0, len(unstarted))
	for _, u := range unstarted {
		if u.SourceUnitID != "program" {
			t.Fatalf("unexpected source unit %q", u.SourceUnitID)
		}
		out = append(out, source[u.Span.StartByte:u.Span.EndByte])
	}
	return out
}

func TestBackgroundFailureLeavesStatementAndBodyUnstartedOnce(t *testing.T) {
	t.Parallel()
	programs := []struct {
		name   string
		source string
		want   []string
	}{
		{
			name:   "simple statement",
			source: "echo one & echo after",
			want:   []string{"echo one", "echo after"},
		},
		{
			name:   "compound body",
			source: "{ echo one; echo two; } & echo after",
			want:   []string{"{ echo one; echo two; }", "echo one", "echo two", "echo after"},
		},
	}
	exits := []string{"beginRecorded", "isolate", "StartJob_stopped", "StartJob_limit"}
	for _, exitKind := range exits {
		for _, prog := range programs {
			t.Run(exitKind+"/"+prog.name, func(t *testing.T) {
				t.Parallel()
				f := newEvalFixture(t)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				units := newUnitRecorder(prog.source)
				switch exitKind {
				case "beginRecorded":
					f.ports.Executions = &failingBeginRecorder{
						unitRecorder: units,
						onBackground: func() error { return errors.New("begin refused") },
					}
				case "isolate":
					f.ports.Executions = &failingBeginRecorder{
						unitRecorder: units,
						onBackground: func() error {
							cancel()
							return nil
						},
					}
				case "StartJob_stopped":
					f.ports.Executions = units
					f.ports.Supervision = &failingJobs{
						fakeJobs: f.jobs,
						startErr: context.Canceled,
					}
				case "StartJob_limit":
					f.ports.Executions = units
					f.ports.Supervision = &failingJobs{
						fakeJobs: f.jobs,
						startErr: &ProgramLimitError{Limit: "jobs", Observed: 1},
					}
				}
				out, err := f.run(t, ctx, prog.source)
				if err == nil && out.Stop == nil {
					t.Fatalf("expected stop or error on %s failure, got neither", exitKind)
				}
				if len(f.jobs.starts) != 0 {
					t.Fatalf("started %d jobs on %s failure, want 0", len(f.jobs.starts), exitKind)
				}
				got := unstartedTexts(t, prog.source, out.Starts.Unstarted())
				if !slices.Equal(got, prog.want) {
					t.Fatalf("unstarted = %q, want %q", got, prog.want)
				}
				seen := map[UnstartedStatement]bool{}
				for _, u := range out.Starts.Unstarted() {
					if seen[u] {
						t.Fatalf("duplicate unstarted statement %+v", u)
					}
					seen[u] = true
				}
			})
		}
	}
}

func TestBackgroundAcceptedJobNotReportedUnstarted(t *testing.T) {
	t.Parallel()
	for _, runAtStart := range []bool{false, true} {
		name := "deferred"
		if runAtStart {
			name = "begins_before_handOver"
		}
		for _, source := range []string{"echo one & echo after", "{ echo one; echo two; } & echo after"} {
			t.Run(name+"/"+source, func(t *testing.T) {
				t.Parallel()
				f := newEvalFixture(t)
				f.ports.Supervision = &failingJobs{fakeJobs: f.jobs, runAtStart: runAtStart}
				out, err := f.run(t, t.Context(), source)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if len(f.jobs.starts) != 1 {
					t.Fatalf("jobs = %d, want 1", len(f.jobs.starts))
				}
				if !runAtStart {
					if got := out.Starts.Unstarted(JobStarts{Starts: f.jobs.starts[0], Joined: false, Ended: false}); len(got) != 0 {
						t.Fatalf("unstarted while running = %q, want empty", unstartedTexts(t, source, got))
					}
					_, _ = f.jobs.runs[0](t.Context(), Streams{})
				}
				if got := out.Starts.Unstarted(JobStarts{Starts: f.jobs.starts[0], Joined: true, Ended: true}); len(got) != 0 {
					t.Fatalf("unstarted after job finished = %q, want empty", unstartedTexts(t, source, got))
				}
			})
		}
	}
}

func TestBackgroundAcceptedJobRecordsHandleEvenIfStoppedRightAfter(t *testing.T) {
	t.Parallel()
	f := newEvalFixture(t)
	f.ports.Supervision = &failingJobs{
		fakeJobs:        f.jobs,
		acceptedWithErr: true,
		startErr:        context.Canceled,
	}
	source := "echo one & echo after"
	out, _ := f.run(t, t.Context(), source)
	if len(out.Jobs) != 1 || out.Jobs[0] != "job-1" {
		t.Fatalf("recorded jobs = %q, want [job-1]", out.Jobs)
	}
	var bgHandle string
	for _, child := range out.Children {
		if child.JobHandle != "" {
			bgHandle = child.JobHandle
			break
		}
	}
	if bgHandle != "job-1" {
		t.Fatalf("background child JobHandle = %q, want job-1", bgHandle)
	}
	got := unstartedTexts(t, source, out.Starts.Unstarted(JobStarts{Starts: f.jobs.starts[0], Joined: false, Ended: false}))
	if !slices.Equal(got, []string{"echo after"}) {
		t.Fatalf("unstarted = %q, want [echo after]", got)
	}
}
