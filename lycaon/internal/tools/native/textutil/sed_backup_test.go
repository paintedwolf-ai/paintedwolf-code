package textutil

import (
	"context"
	"io"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestSedBackupNonseekableReplayAdmission(t *testing.T) {
	for _, maximum := range []int64{64, 8} {
		t.Run(strconv.FormatInt(maximum, 10), func(t *testing.T) {
			h := newHarness(t)
			h.seed("original", "original\n")
			h.owners.limits["spill_bytes"] = maximum
			request, release := h.bind("sed -i.bak p original")
			defer release()
			prepared, err := h.owners.Prepare(t.Context(), request)
			testutil.FailErr(t, "prepare real command", err)
			inv := newInvocation(t.Context(), prepared, h.ports(), commandprogram.Streams{Output: io.Discard})
			defer inv.close()
			run := sedRun{inv: inv}
			text := "first\x00\xff\nsecond\n"
			backup, err := run.prepareBackup(prepared.Argv.Operands()[0], io.NopCloser(strings.NewReader(text)), ".bak")
			if backup == nil || backup.stage == nil {
				t.Fatalf("backup=%+v quota=%d err=%v", backup, h.quota.used, err)
			}
			if maximum >= int64(len(text)) {
				testutil.FailErr(t, "stage nonseekable backup", err)
				if h.quota.used < int64(len(text)) {
					t.Fatalf("accepted backup reserved %d bytes, want at least %d", h.quota.used, len(text))
				}
				data, readErr := io.ReadAll(backup.replay)
				testutil.FailErr(t, "read bounded fixture replay", readErr)
				if string(data) != text {
					t.Fatalf("replayed %q", data)
				}
			} else {
				limit := toolrejection.AsToolReject(err)
				if limit == nil || limit.Code != policycode.CommandLimitExceeded || limit.Data["limit_id"] != "spill_bytes" || limit.Data["maximum"] != maximum || limit.Data["observed"] != int64(len(text)) {
					t.Fatalf("spill refusal %v", err)
				}
				if h.quota.used != 0 {
					t.Fatalf("rejected backup reserved %d bytes, want 0", h.quota.used)
				}
			}
			testutil.FailErr(t, "abandon unpublished backup", backup.stage.Abandon(context.WithoutCancel(t.Context())))
			testutil.FailErr(t, "close backup", backup.Close())
			testutil.FailErr(t, "close backup again", backup.Close())
			inv.close()
			if h.quota.used != 0 || h.memory.InUse().Working != 0 {
				t.Fatalf("retained quota=%d memory=%+v", h.quota.used, h.memory.InUse())
			}
		})
	}
}

type evictingSpillQuota struct {
	free    int64
	older   int64
	held    int64
	evicted int
}

func (q *evictingSpillQuota) ReserveFreeSpill(_ context.Context, n int64) (func(), error) {
	if q.held+n > q.free {
		return nil, &toolcontract.ProgramMemoryLimitError{LimitID: "session_spill_bytes", Maximum: q.free, Observed: q.held + n}
	}
	q.held += n
	return func() { q.held -= n }, nil
}

func (q *evictingSpillQuota) ReserveSpill(_ context.Context, n int64) (func(), error) {
	if q.held+n > q.free {
		if q.older > 0 && q.held+n <= q.free+q.older {
			q.free += q.older
			q.older = 0
			q.evicted++
		} else {
			return nil, &toolcontract.ProgramMemoryLimitError{LimitID: "session_spill_bytes", Maximum: q.free, Observed: q.held + n}
		}
	}
	q.held += n
	return func() { q.held -= n }, nil
}

func (q *evictingSpillQuota) NewSpillHold() tooloutput.SpillHold {
	return testutil.NewSpillHold(q.ReserveSpill, q.ReserveFreeSpill)
}

func TestSedBackupShortPipePreservesOlderOutputAndLargePipeMakesRoom(t *testing.T) {
	for _, tc := range []struct {
		name        string
		text        string
		wantEvicted int
	}{
		{name: "short_pipe_keeps_older", text: "short\n", wantEvicted: 0},
		{name: "large_pipe_evicts_older", text: strings.Repeat("x", 128), wantEvicted: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.seed("original", "original\n")
			h.owners.limits["spill_bytes"] = 256 << 10
			quota := &evictingSpillQuota{free: 64, older: 128 << 10}
			ports := h.ports()
			ports.Admission = quota
			request, release := h.bind("sed -i.bak p original")
			defer release()
			prepared, err := h.owners.Prepare(t.Context(), request)
			testutil.FailErr(t, "prepare sed command", err)
			inv := newInvocation(t.Context(), prepared, ports, commandprogram.Streams{Output: io.Discard})
			defer inv.close()
			run := sedRun{inv: inv}
			backup, err := run.prepareBackup(prepared.Argv.Operands()[0], io.NopCloser(strings.NewReader(tc.text)), ".bak")
			testutil.FailErr(t, "prepare backup", err)
			data, err := io.ReadAll(backup.replay)
			testutil.FailErr(t, "read replay", err)
			if string(data) != tc.text {
				t.Fatalf("replayed %d bytes, want %d", len(data), len(tc.text))
			}
			testutil.FailErr(t, "abandon backup", backup.stage.Abandon(context.WithoutCancel(t.Context())))
			testutil.FailErr(t, "close backup", backup.Close())
			if quota.evicted != tc.wantEvicted {
				t.Fatalf("evicted = %d, want %d", quota.evicted, tc.wantEvicted)
			}
			if quota.held != 0 {
				t.Fatalf("leaked running reservation: held=%d", quota.held)
			}
		})
	}
}
