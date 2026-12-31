package protection

import (
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubProtectionJobs struct {
	exec   []bgprocess.ActiveExecutionJob
	direct []bgprocess.ActiveDirectIPJob
}

func (s stubProtectionJobs) ActiveExecutionJobs(string) []bgprocess.ActiveExecutionJob {
	return s.exec
}

func (s stubProtectionJobs) ActiveDirectIPJobs(string) []bgprocess.ActiveDirectIPJob {
	return s.direct
}

func TestBuildProtectionStateShowsUnknownBackgroundJobLivenessAsUnknown(t *testing.T) {
	if got := BuildProtectionState("sess-empty", stubProtectionJobs{}); got != nil {
		t.Fatalf("empty protection state = %+v, want nil", got)
	}

	jobs := stubProtectionJobs{
		exec: []bgprocess.ActiveExecutionJob{
			{Handle: "bg-exec-1", ToolCallID: "tc-exec-1", Capability: "shell", Status: api.JobLivenessUnknown},
		},
		direct: []bgprocess.ActiveDirectIPJob{
			{Handle: "bg-ip-active", ToolCallID: "tc-ip-1", Status: api.JobLivenessActive},
			{Handle: "bg-ip-unknown", ToolCallID: "tc-ip-2", Status: api.JobLivenessUnknown},
		},
	}

	svc := New()
	svc.SetJobs(jobs)
	var reconstructed []string
	svc.SetDirectIPReconstructHook(func(_, handle, _ string) {
		reconstructed = append(reconstructed, handle)
	})

	prot := svc.ProtectionStateForSession("sess-1")
	if prot == nil {
		t.Fatal("ProtectionStateForSession = nil, want populated protection state")
	}
	if len(prot.BackgroundExecution) != 1 || prot.BackgroundExecution[0].Status != api.SessionBackgroundDirectStatusUnknown {
		t.Fatalf("BackgroundExecution = %+v, want 1 unknown status", prot.BackgroundExecution)
	}
	if len(prot.BackgroundDirect) != 2 ||
		prot.BackgroundDirect[0].Status != api.SessionBackgroundDirectStatusActive ||
		prot.BackgroundDirect[1].Status != api.SessionBackgroundDirectStatusUnknown {
		t.Fatalf("BackgroundDirect = %+v, want [active, unknown]", prot.BackgroundDirect)
	}
	if len(reconstructed) != 2 {
		t.Fatalf("first call emitted %v, want 2 handles", reconstructed)
	}

	// Second call deduplicates already-emitted direct-IP handles.
	_ = svc.ProtectionStateForSession("sess-1")
	if len(reconstructed) != 2 {
		t.Fatalf("second call re-emitted handles: %v", reconstructed)
	}
}
