package hitl

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

type pollStub struct {
	polls     int
	resp      *CheckpointResponse
	err       error
	failFirst int
	onPoll    func(int)
}

func (s *pollStub) PollCheckpoint(context.Context, string) (*CheckpointResponse, error) {
	s.polls++
	if s.onPoll != nil {
		s.onPoll(s.polls)
	}
	if s.failFirst > 0 && s.polls <= s.failFirst {
		return nil, s.err
	}
	if s.failFirst == 0 && s.err != nil {
		return nil, s.err
	}
	if s.polls < 2 {
		return &CheckpointResponse{Status: DecisionStatusPending}, nil
	}
	return s.resp, nil
}

func TestWaitForCheckpointReturnsWhenResolved(t *testing.T) {
	stub := &pollStub{resp: &CheckpointResponse{Status: DecisionStatusApproved}}
	got, err := WaitForCheckpoint(context.Background(), stub, "cp-1")
	testutil.FailErr(t, "WaitForCheckpoint", err)
	if got.Status != DecisionStatusApproved {
		t.Fatalf("status = %s", got.Status)
	}
	if stub.polls < 2 {
		t.Fatalf("polls = %d", stub.polls)
	}
}

func TestWaitForCheckpointHonorsCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := WaitForCheckpoint(ctx, &pollStub{resp: &CheckpointResponse{Status: DecisionStatusPending}}, "cp-1")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

func TestWaitForCheckpointContinuesOnTransientPollError(t *testing.T) {
	stub := &pollStub{
		failFirst: 1,
		err:       errors.New("transient read failure"),
		resp:      &CheckpointResponse{Status: DecisionStatusApproved},
	}
	got, err := WaitForCheckpoint(context.Background(), stub, "cp-1")
	testutil.FailErr(t, "WaitForCheckpoint", err)
	if got.Status != DecisionStatusApproved {
		t.Fatalf("status = %s, want approved", got.Status)
	}
	if stub.polls < 2 {
		t.Fatalf("polls = %d, want at least 2", stub.polls)
	}
}

func TestWaitForCheckpointReturnsNotFound(t *testing.T) {
	_, err := WaitForCheckpoint(context.Background(), &pollStub{err: ErrCheckpointNotFound}, "cp-1")
	if !errors.Is(err, ErrCheckpointNotFound) {
		t.Fatalf("err = %v, want ErrCheckpointNotFound", err)
	}
}

func TestWaitForCheckpointStopsWhenCanceledDuringPersistentError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stub := &pollStub{
		err: errors.New("store unreadable"),
		onPoll: func(n int) {
			if n >= 2 {
				cancel()
			}
		},
	}
	_, err := WaitForCheckpoint(ctx, stub, "cp-1")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if stub.polls < 2 {
		t.Fatalf("polls = %d, want at least 2", stub.polls)
	}
}
