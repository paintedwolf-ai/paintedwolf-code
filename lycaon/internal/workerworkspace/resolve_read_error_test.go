package workerworkspace

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/worker"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type failingWorkerTasks struct {
	worker.WorkerTasks
	err error
}

func (f *failingWorkerTasks) ReadTask(context.Context, string) (*wire.WorkerTask, bool, error) {
	return nil, false, f.err
}

func TestDescriptorForJobReturnsUnavailableOnTaskReadError(t *testing.T) {
	boom := errors.New("task table unreadable")
	svc := &Service{
		tasks: &failingWorkerTasks{err: boom},
	}
	_, err := svc.DescriptorForJob(t.Context(), people.Person{}, "proj-1", "sess-1", "job-1")
	var fault *Fault
	if !errors.As(err, &fault) || fault.Kind != FaultUnavailable || !errors.Is(err, boom) {
		t.Fatalf("DescriptorForJob err = %v, want FaultUnavailable wrapping %v", err, boom)
	}
}
