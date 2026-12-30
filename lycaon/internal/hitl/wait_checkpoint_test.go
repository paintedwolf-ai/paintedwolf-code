package hitl

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func realSQLiteBusyError(t *testing.T) error {
	t.Helper()
	path := filepath.Join(t.TempDir(), "busy.db")
	dsn := "file:" + filepath.ToSlash(path) + "?_pragma=busy_timeout(0)&_pragma=journal_mode(DELETE)"
	holder, err := sql.Open("sqlite", dsn)
	testutil.FailErr(t, "open holder", err)
	defer func() { _ = holder.Close() }()
	_, err = holder.Exec(`CREATE TABLE cp(status TEXT)`)
	testutil.FailErr(t, "create table", err)
	reader, err := sql.Open("sqlite", dsn)
	testutil.FailErr(t, "open reader", err)
	defer func() { _ = reader.Close() }()
	_, err = holder.Exec(`BEGIN EXCLUSIVE`)
	testutil.FailErr(t, "begin exclusive", err)
	_, busyErr := reader.Exec(`SELECT status FROM cp LIMIT 1`)
	_, _ = holder.Exec(`ROLLBACK`)
	if !db.IsTransientLock(busyErr) {
		t.Fatalf("expected SQLITE_BUSY error, got %v", busyErr)
	}
	return busyErr
}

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
		return &CheckpointResponse{Status: api.CheckpointStatusPending}, nil
	}
	return s.resp, nil
}

func TestWaitForCheckpointReturnsWhenResolved(t *testing.T) {
	stub := &pollStub{resp: &CheckpointResponse{Status: api.CheckpointStatusApproved}}
	got, err := WaitForCheckpoint(context.Background(), stub, "cp-1")
	testutil.FailErr(t, "WaitForCheckpoint", err)
	if got.Status != api.CheckpointStatusApproved {
		t.Fatalf("status = %s", got.Status)
	}
	if stub.polls < 2 {
		t.Fatalf("polls = %d", stub.polls)
	}
}

func TestWaitForCheckpointHonorsCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := WaitForCheckpoint(ctx, &pollStub{resp: &CheckpointResponse{Status: api.CheckpointStatusPending}}, "cp-1")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

func TestWaitForCheckpointContinuesOnTransientPollError(t *testing.T) {
	stub := &pollStub{
		failFirst: 1,
		err:       realSQLiteBusyError(t),
		resp:      &CheckpointResponse{Status: api.CheckpointStatusApproved},
	}
	got, err := WaitForCheckpoint(context.Background(), stub, "cp-1")
	testutil.FailErr(t, "WaitForCheckpoint", err)
	if got.Status != api.CheckpointStatusApproved {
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

func TestWaitForCheckpointStopsWhenCanceledDuringTransientError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stub := &pollStub{
		err: realSQLiteBusyError(t),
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

func TestWaitForCheckpointEndsImmediatelyOnPermanentPollError(t *testing.T) {
	t.Run("closed_store", func(t *testing.T) {
		handle, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "closed.db"))
		testutil.FailErr(t, "open", err)
		testutil.FailErr(t, "close", handle.Close())
		_, closedErr := handle.Exec(`SELECT 1`)
		if !db.IsDatabaseClosed(closedErr) {
			t.Fatalf("closed handle error = %v, want IsDatabaseClosed", closedErr)
		}
		stub := &pollStub{err: closedErr}
		got, err := WaitForCheckpoint(t.Context(), stub, "cp-1")
		if got != nil {
			t.Fatalf("resp = %+v, want nil", got)
		}
		if !errors.Is(err, ErrCheckpointUnreadable) || !db.IsDatabaseClosed(err) {
			t.Fatalf("err = %v, want ErrCheckpointUnreadable wrapping closed store", err)
		}
		if stub.polls != 1 {
			t.Fatalf("polls = %d, want 1", stub.polls)
		}
	})

	t.Run("unreadable_answer", func(t *testing.T) {
		corrupt := errors.New("corrupt checkpoint payload")
		stub := &pollStub{err: corrupt}
		got, err := WaitForCheckpoint(t.Context(), stub, "cp-1")
		if got != nil {
			t.Fatalf("resp = %+v, want nil", got)
		}
		if !errors.Is(err, ErrCheckpointUnreadable) || !errors.Is(err, corrupt) {
			t.Fatalf("err = %v, want ErrCheckpointUnreadable wrapping %v", err, corrupt)
		}
		if stub.polls != 1 {
			t.Fatalf("polls = %d, want 1", stub.polls)
		}
	})

	t.Run("sqlite_busy_retries_until_unlocked", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "busy.db")
		dsn := "file:" + filepath.ToSlash(path) + "?_pragma=busy_timeout(0)&_pragma=journal_mode(DELETE)"
		holder, err := sql.Open("sqlite", dsn)
		testutil.FailErr(t, "open holder", err)
		defer func() { _ = holder.Close() }()
		_, err = holder.Exec(`CREATE TABLE cp(status TEXT)`)
		testutil.FailErr(t, "create table", err)
		_, err = holder.Exec(`INSERT INTO cp(status) VALUES('approved')`)
		testutil.FailErr(t, "insert row", err)
		reader, err := sql.Open("sqlite", dsn)
		testutil.FailErr(t, "open reader", err)
		defer func() { _ = reader.Close() }()

		_, err = holder.Exec(`BEGIN EXCLUSIVE`)
		testutil.FailErr(t, "begin exclusive", err)
		polls := 0
		poller := sqliteBusyPollFunc(func(ctx context.Context, _ string) (*CheckpointResponse, error) {
			polls++
			var status string
			if qErr := reader.QueryRowContext(ctx, `SELECT status FROM cp LIMIT 1`).Scan(&status); qErr != nil {
				_, _ = holder.Exec(`ROLLBACK`)
				return nil, qErr
			}
			return &CheckpointResponse{Status: api.CheckpointStatus(status)}, nil
		})
		got, err := WaitForCheckpoint(t.Context(), poller, "cp-1")
		testutil.FailErr(t, "WaitForCheckpoint", err)
		if got == nil || got.Status != api.CheckpointStatusApproved {
			t.Fatalf("resp = %+v, want approved", got)
		}
		if polls < 2 {
			t.Fatalf("polls = %d, want at least 2 after SQLITE_BUSY", polls)
		}
	})
}

type sqliteBusyPollFunc func(context.Context, string) (*CheckpointResponse, error)

func (f sqliteBusyPollFunc) PollCheckpoint(ctx context.Context, id string) (*CheckpointResponse, error) {
	return f(ctx, id)
}
