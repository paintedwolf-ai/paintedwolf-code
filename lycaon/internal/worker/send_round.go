package worker

import (
	"context"

	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type roundQueue interface {
	Enqueue(ctx context.Context, task api.WorkerTask) (string, error)
	ReleaseAdmitted(ctx context.Context, jobID string) error
}

// RoundAdmission names the worker a job runs for and the round it opens.
type RoundAdmission struct {
	Actor    workerrecords.Actor
	Op       workerrecords.Op
	WorkerID string
	Spec     workerrecords.RoundSpec
}

// SentRound names what SendRound recorded, also when it returns an error.
type SentRound struct {
	JobID    string
	Admitted bool
}

// SendRound enqueues a worker's job held, admits it as the worker's round, and
// releases it, so no executor claims a job without a round. beforeRelease runs
// while the admitted job is still held. An error after the job was enqueued
// leaves it held.
func SendRound(ctx context.Context, queue roundQueue, records *workerrecords.Store, task api.WorkerTask, admission RoundAdmission, beforeRelease func(ctx context.Context, jobID string) error) (SentRound, error) {
	task.Status = api.WorkerStatusHeld
	jobID, err := queue.Enqueue(ctx, task)
	if err != nil {
		return SentRound{}, err
	}
	sent := SentRound{JobID: jobID}
	admission.Spec.JobID = jobID
	if _, err := records.AdmitRound(ctx, admission.Actor, admission.Op, admission.WorkerID, admission.Spec); err != nil {
		return sent, err
	}
	sent.Admitted = true
	if beforeRelease != nil {
		if err := beforeRelease(ctx, jobID); err != nil {
			return sent, err
		}
	}
	return sent, queue.ReleaseAdmitted(ctx, jobID)
}
