package bgprocess

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRefusalNoticePublishesOnlyUnshownRefusals(t *testing.T) {
	var notices []RefusalNotice
	r := NewRegistry(DefaultConfig(), Hooks{Refused: func(_ context.Context, notice RefusalNotice) {
		notices = append(notices, notice)
	}})
	lease := &recordingLease{}
	proc := &Process{
		Handle: "job", SessionID: "session", kind: processKindProgram, running: true, mode: JobModeBackground,
		processIOState: processIOState{originTool: "command"},
		processConfinementState: processConfinementState{
			boundary: confine.Boundary{Applied: true},
			program:  programStages{live: []StageLease{lease}},
		},
	}
	r.jobs.sessions[proc.SessionID] = map[string]*Process{proc.Handle: proc}
	lease.refuse("network-bind", "/tmp/first.sock", confine.RecoverHostExecution)
	r.Output.offerRefusals(t.Context(), proc)
	if len(notices) != 1 || notices[0].Handle != proc.Handle {
		t.Fatalf("first refusal notices = %+v", notices)
	}
	obs, total, unshown, ok := r.RefusalObservation(proc.SessionID, proc.Handle)
	if !ok || total != 1 || unshown != 1 || !obs.Running {
		t.Fatalf("first RefusalObservation = (%+v, total=%d, unshown=%d, ok=%v)", obs, total, unshown, ok)
	}
	// Offering does not advance the watermark; confirming delivery does.
	if proc.refusals.count() != 0 {
		t.Fatalf("offer advanced watermark to %d", proc.refusals.count())
	}
	r.Output.ConfirmRefusalsDelivered(proc.SessionID, proc.Handle, 1)
	r.Output.offerRefusals(t.Context(), proc)
	if len(notices) != 1 {
		t.Fatalf("already delivered refusal produced %d notices", len(notices))
	}
	lease.refuse("signal", "", confine.RecoverProcessControl)
	r.Output.NoteRefusalsShown(proc.SessionID, proc.Handle, 2)
	r.Output.NoteRefusalsShown(proc.SessionID, proc.Handle, 1)
	r.Output.offerRefusals(t.Context(), proc)
	if len(notices) != 1 {
		t.Fatalf("already shown refusal produced %d notices", len(notices))
	}
	lease.refuse("network-bind", "/tmp/next.sock", confine.RecoverHostExecution)
	r.Output.offerRefusals(t.Context(), proc)
	if len(notices) != 2 {
		t.Fatalf("later refusal notices = %+v", notices)
	}
	if _, total, unshown, ok := r.RefusalObservation(proc.SessionID, proc.Handle); !ok || total != 3 || unshown != 1 {
		t.Fatalf("later RefusalObservation = (total=%d, unshown=%d, ok=%v)", total, unshown, ok)
	}
}

func TestRefusalNoticeStaysQuietForInvisibleOrEndedJobs(t *testing.T) {
	for _, tc := range []struct {
		name string
		proc *Process
	}{
		{"awaited", &Process{running: true, silent: true, mode: JobModeAwaited}},
		{"silent background", &Process{running: true, silent: true, mode: JobModeBackground}},
		{"discarded", &Process{running: true, processRuntimeState: processRuntimeState{discarded: true}}},
		{"ended", &Process{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRegistry(DefaultConfig(), Hooks{Refused: func(context.Context, RefusalNotice) {
				t.Fatal("invisible or ended job published a refusal notice")
			}})
			lease := &recordingLease{}
			lease.refuse("signal", "", confine.RecoverProcessControl)
			tc.proc.kind = processKindProgram
			tc.proc.program.live = []StageLease{lease}
			r.Output.offerRefusals(t.Context(), tc.proc)
			if tc.proc.refusals.count() != 0 {
				t.Fatal("suppressed notice consumed an unshown refusal")
			}
		})
	}
}

func TestRefusalNoticeCoalescesOneBurst(t *testing.T) {
	r := NewRegistry(DefaultConfig(), Hooks{Refused: func(context.Context, RefusalNotice) {}})
	proc := &Process{running: true}
	r.Output.refusalObserved(t.Context(), proc)
	r.jobs.mu.Lock()
	first := proc.refusalNotice
	r.jobs.mu.Unlock()
	if first == nil {
		t.Fatal("running job did not schedule a refusal notice")
	}
	defer first.Stop()
	r.Output.refusalObserved(t.Context(), proc)
	r.jobs.mu.Lock()
	same := proc.refusalNotice == first
	proc.running = false
	r.jobs.mu.Unlock()
	if !same {
		t.Fatal("a second refusal scheduled another notice in the same burst")
	}
}

func TestRefusalNoticeRetainsDetachedProcessContext(t *testing.T) {
	type contextKey struct{}
	request, cancel := context.WithCancel(context.WithValue(t.Context(), contextKey{}, "process-owner"))
	process := context.WithoutCancel(request)
	cancel()
	var published context.Context
	r := NewRegistry(DefaultConfig(), Hooks{Refused: func(ctx context.Context, _ RefusalNotice) {
		published = ctx
	}})
	lease := &recordingLease{}
	lease.refuse("signal", "", confine.RecoverProcessControl)
	proc := &Process{kind: processKindProgram, running: true, processConfinementState: processConfinementState{program: programStages{live: []StageLease{lease}}}}
	r.Output.offerRefusals(process, proc)
	if published == nil || published.Value(contextKey{}) != "process-owner" || published.Err() != nil {
		t.Fatalf("refusal notice lost its process context: %v", published)
	}
}

func TestConfirmRefusalsDeliveredImmediatelyOffersRemainder(t *testing.T) {
	var notices []RefusalNotice
	r := NewRegistry(DefaultConfig(), Hooks{Refused: func(_ context.Context, notice RefusalNotice) {
		notices = append(notices, notice)
	}})
	lease := &recordingLease{}
	proc := &Process{
		Handle: "job", SessionID: "session", kind: processKindProgram, running: true, mode: JobModeBackground,
		processIOState: processIOState{originTool: "command"},
		processConfinementState: processConfinementState{
			boundary: confine.Boundary{Applied: true},
			program:  programStages{live: []StageLease{lease}},
		},
	}
	r.jobs.sessions[proc.SessionID] = map[string]*Process{proc.Handle: proc}
	lease.refuse("network-bind", "/tmp/first.sock", confine.RecoverHostExecution)
	lease.refuse("network-bind", "/tmp/second.sock", confine.RecoverHostExecution)

	// Confirming delivery of only the first refusal immediately offers a notice for the second.
	r.Output.ConfirmRefusalsDelivered(proc.SessionID, proc.Handle, 1)
	if len(notices) != 1 || proc.refusals.count() != 1 {
		t.Fatalf("remainder offer = %d notices, shown=%d, want 1/1", len(notices), proc.refusals.count())
	}
	// Confirming delivery of both leaves nothing unshown and emits no extra notice.
	r.Output.ConfirmRefusalsDelivered(proc.SessionID, proc.Handle, 2)
	if len(notices) != 1 || proc.refusals.count() != 2 {
		t.Fatalf("settled delivery = %d notices, shown=%d, want 1/2", len(notices), proc.refusals.count())
	}
	if _, _, _, ok := (*Registry)(nil).RefusalObservation(proc.SessionID, proc.Handle); ok {
		t.Fatal("nil Registry.RefusalObservation returned ok=true")
	}
	if _, _, _, ok := r.RefusalObservation(proc.SessionID, "missing"); ok {
		t.Fatal("missing handle RefusalObservation returned ok=true")
	}
	if _, ok := (*Registry)(nil).UnshownRefusalNotice(proc.SessionID, proc.Handle); ok {
		t.Fatal("nil Registry.UnshownRefusalNotice returned ok=true")
	}
	if _, ok := r.UnshownRefusalNotice(proc.SessionID, "missing"); ok {
		t.Fatal("missing handle UnshownRefusalNotice returned ok=true")
	}
	if _, ok := r.UnshownRefusalNotice(proc.SessionID, proc.Handle); ok {
		t.Fatal("UnshownRefusalNotice returned ok=true when all refusals were already shown")
	}
	lease.refuse("network-bind", "/tmp/third.sock", confine.RecoverHostExecution)
	gotNotice, ok := r.UnshownRefusalNotice(proc.SessionID, proc.Handle)
	if !ok || gotNotice.Handle != proc.Handle || gotNotice.SessionID != proc.SessionID {
		t.Fatalf("UnshownRefusalNotice = (%+v, %v), want running job notice", gotNotice, ok)
	}
}

// A job's time is the same while it runs and at its end: neither counts what it
// waited on a person.
func TestARunningJobAndItsEndCountTheSameTime(t *testing.T) {
	completions := make(chan Completion, 1)
	r := NewRegistry(DefaultConfig(), Hooks{Complete: func(_ context.Context, completion Completion) { completions <- completion }})
	handle, _ := runningProgram(t, r, ProgramHistory{})
	proc, err := r.jobs.lookup("session", handle)
	testutil.FailErr(t, "look up program job", err)
	r.jobs.mu.Lock()
	proc.startedAt, proc.personWaited = proc.startedAt.Add(-3*time.Hour), 2*time.Hour
	r.jobs.mu.Unlock()
	running := r.RunTime("session", handle)
	_, err = r.Lifecycle.Stop("session", handle, TerminationStoppedByAgent)
	testutil.FailErr(t, "stop program job", err)
	ended := (<-completions).RunTime()
	if running < time.Hour || running > ended || ended >= 2*time.Hour {
		t.Errorf("the job ran %s, and %s at its end", running, ended)
	}
}
