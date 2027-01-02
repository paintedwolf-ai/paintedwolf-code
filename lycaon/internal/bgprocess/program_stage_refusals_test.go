package bgprocess

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/testutil"
)

// recordingLease reports refusals the test records, as a kernel feed would.
type recordingLease struct {
	mu       sync.Mutex
	refusals confine.SandboxRefusals
	hosts    []confine.EgressHost
	omitted  int
}

func (l *recordingLease) ObservedHosts() []confine.EgressHost         { return l.hosts }
func (l *recordingLease) OnListening(func()) bool                     { return true }
func (l *recordingLease) Listening(context.Context) ([]uint16, error) { return nil, nil }
func (l *recordingLease) HostsOmitted() int                           { return l.omitted }

func (l *recordingLease) Refusals() confine.SandboxRefusals {
	l.mu.Lock()
	defer l.mu.Unlock()
	return confine.SandboxRefusals{Witness: confine.WitnessKernel, Refusals: append([]confine.SandboxRefusal(nil), l.refusals.Refusals...)}
}

func (l *recordingLease) LineageID() string { return "" }

func (l *recordingLease) refuse(operation, target string, recovery confine.RefusalRecovery) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.refusals.Refusals = append(l.refusals.Refusals, confine.SandboxRefusal{Operation: operation, Target: target, Count: 1, Recovery: recovery})
}

func appliedStage(lease StageLease) ProgramStage {
	return ProgramStage{Boundary: confine.Boundary{Applied: true}, Lease: lease}
}

// noticeRecorder collects refusal notices in arrival order.
type noticeRecorder struct{ notices chan RefusalNotice }

func newNoticeRecorder() *noticeRecorder {
	return &noticeRecorder{notices: make(chan RefusalNotice, 8)}
}

func (n *noticeRecorder) publish(_ context.Context, notice RefusalNotice) {
	n.notices <- notice
}

func (n *noticeRecorder) next(t *testing.T) RefusalNotice {
	t.Helper()
	select {
	case notice := <-n.notices:
		return notice
	case <-t.Context().Done():
		t.Fatal("no refusal notice arrived")
		return RefusalNotice{}
	}
}

func (n *noticeRecorder) none(t *testing.T) {
	t.Helper()
	select {
	case notice := <-n.notices:
		t.Fatalf("unexpected refusal notice %+v", notice)
	default:
	}
}

// runningProgram starts a program job that runs until the test releases it.
func runningProgram(t *testing.T, r *Registry, history ProgramHistory) (handle string, finish func()) {
	t.Helper()
	release := make(chan struct{})
	handle, err := r.StartProgram(t.Context(), ProgramJobSpec{
		SessionID: "session", CommandLine: "colima start", OriginTool: "command", ToolCallID: "call", History: history,
		Run: func(ctx context.Context, _, _ io.Writer) (ProgramJobResult, error) {
			select {
			case <-release:
				return ProgramJobResult{}, nil
			case <-ctx.Done():
				return ProgramJobResult{ExitCode: 130}, ctx.Err()
			}
		},
	})
	testutil.FailErr(t, "start program job", err)
	var once sync.Once
	finish = func() { once.Do(func() { close(release) }) }
	t.Cleanup(finish)
	return handle, finish
}

func TestContinuedProgramStartsFromItsForegroundHistory(t *testing.T) {
	r := NewRegistry(DefaultConfig(), Hooks{})
	failed := refusedEnd("limactl", "network-bind")
	shown := failed.Refusals
	handle, _ := runningProgram(t, r, ProgramHistory{
		Boundary: confine.Boundary{Applied: true}, Settled: shown, Programs: failed.Programs,
		Network: []confine.EgressHost{{Host: "github.com", Port: 443}},
	})

	snapshot, err := r.Output.ReadRawOutput("session", handle, 0)
	testutil.FailErr(t, "read program output", err)
	if !snapshot.Confinement.Boundary.Applied {
		t.Fatal("a continued confined program reported no applied boundary")
	}
	if got := snapshot.Confinement.Refusals().Refusals; len(got) != 1 || got[0].Target != shown.Refusals[0].Target {
		t.Fatalf("continued program refusals = %+v", got)
	}
	if got := snapshot.Confinement.Network(); len(got) != 1 || got[0].Host != "github.com" {
		t.Fatalf("continued program network = %+v", got)
	}
	if _, failures, untold, _ := r.RefusalObservation("session", handle); failures != 1 || untold != 0 {
		t.Fatalf("of %d failures the promoting result told of, %d are untold", failures, untold)
	}
}

// A job lists what its stages were refused while they run and after they ended.
func TestAJobListsWhatItsStagesWereRefused(t *testing.T) {
	r := NewRegistry(DefaultConfig(), Hooks{})
	handle, _ := runningProgram(t, r, ProgramHistory{Boundary: confine.Boundary{Applied: true}})
	lease := &recordingLease{}
	lease.refuse("network-bind", "/Users/person/.lima/colima/ha.sock", confine.RecoverHostExecution)
	settle := r.AttachProgramStage("session", handle, appliedStage(lease))
	lease.refuse("file-write-create", "/opt/shared/out", confine.RecoverWriteRoot)
	for _, state := range []string{"running", "ended"} {
		if obs, _, _, ok := r.RefusalObservation("session", handle); !ok || len(obs.Refusals.Refusals) != 2 {
			t.Fatalf("%s stage: observation = %+v (%t)", state, obs, ok)
		}
		settle(StageEnd{Refusals: lease.Refusals()})
	}
}

func TestAProgramWorksInTheFoldersOfItsRunningStages(t *testing.T) {
	r := NewRegistry(DefaultConfig(), Hooks{})
	api, docs := Folder{RootID: "api", Dir: t.TempDir()}, Folder{RootID: "docs", Dir: t.TempDir()}
	inAPI, inDocs := NewProgramStay(api), NewProgramStay(docs)
	handle, _ := runningProgram(t, r, ProgramHistory{Stays: []*ProgramStay{inDocs}})
	testutil.FailErr(t, "enter a folder", r.EnterFolder("session", handle, inAPI))

	works := func(folder Folder) int {
		return len(r.ProjectProcessesUnderRoot(t.Context(), "", map[string]struct{}{"session": {}}, folder))
	}
	if works(api) != 1 || works(Folder{RootID: "api", Dir: t.TempDir()}) != 1 || works(docs) != 1 {
		t.Fatal("a running stage's folder did not name its program")
	}
	inAPI.End()
	inDocs.End()
	if works(api) != 0 || works(docs) != 0 {
		t.Fatal("a folder kept a program whose stages there had ended")
	}
}

// A foreground program can be continued as a job while one of its processes
// works in a folder that is being removed. The job must not take that over.
func TestAProgramDoesNotContinueInAFolderBeingRemoved(t *testing.T) {
	r := NewRegistry(DefaultConfig(), Hooks{})
	folder := Folder{Dir: t.TempDir()}
	t.Cleanup(r.Lifecycle.FenceRoot("project", folder))
	stay := NewProgramStay(folder)
	start := func() error {
		_, err := r.StartProgram(t.Context(), ProgramJobSpec{
			SessionID: "session", ProjectID: "project", CommandLine: "make", History: ProgramHistory{Stays: []*ProgramStay{stay}},
			Run: func(context.Context, io.Writer, io.Writer) (ProgramJobResult, error) { return ProgramJobResult{}, nil },
		})
		return err
	}
	if err := start(); !errors.Is(err, ErrTeardownInProgress) {
		t.Fatalf("continue in a folder being removed: %v", err)
	}
	stay.End()
	testutil.FailErr(t, "continue after its process left the folder", start())
}
