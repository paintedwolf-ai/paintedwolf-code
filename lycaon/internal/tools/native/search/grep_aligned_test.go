package search

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
)

type alignedSpillQuota struct {
	maximum, held, peak int64
	failure             error
}

func (q *alignedSpillQuota) ReserveSpill(_ context.Context, n int64) (func(), error) {
	if q.failure != nil {
		return nil, q.failure
	}
	if n > q.maximum-q.held {
		return nil, errors.New("fixture spill quota exhausted")
	}
	q.held += n
	q.peak = max(q.peak, q.held)
	return func() { q.held -= n }, nil
}

func (q *alignedSpillQuota) ReserveFreeSpill(ctx context.Context, n int64) (func(), error) {
	return q.ReserveSpill(ctx, n)
}

func (q *alignedSpillQuota) NewSpillHold() tooloutput.SpillHold {
	return testutil.NewSpillHold(q.ReserveSpill, q.ReserveFreeSpill)
}
func TestGrepAlignedStdinUsesBoundedSpoolAndReleasesQuota(t *testing.T) {
	for _, input := range []string{"yes\nno\n", "yes\nno\nx", "yes\nno\nxx"} {
		h := newHarness(t, nil)
		quota := &alignedSpillQuota{maximum: 8}
		h.owners.Admission = quota
		h.owners.overrides = map[string]int64{"spill_bytes": 8}
		memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 1 << 20, State: 1 << 20})
		testutil.FailErr(t, "toolcontract.NewProgramMemory failed", err)
		h.owners.Revisions.Memory = memory
		result := h.exec(input, "grep", "-T", "-n", "yes")
		wantPeak := int64(len(input))
		if len(input) > 8 {
			result.refused(t, "aligned spill capacity", "COMMAND_LIMIT_EXCEEDED")
			wantPeak = 0
		} else {
			result.expect(t, "aligned prefixes", "1:\tyes\n", "", 0)
		}
		if quota.held != 0 || quota.peak != wantPeak || memory.InUse() != (toolcontract.ProgramMemoryUsage{}) {
			t.Fatalf("held spill %d peak %d (want %d) memory %+v", quota.held, quota.peak, wantPeak, memory.InUse())
		}
	}
}

type countingStdinReader struct {
	r     io.Reader
	reads int
}

func (c *countingStdinReader) Read(p []byte) (int, error) {
	c.reads++
	return c.r.Read(p)
}

func TestGrepAlignedStdinRefusesQuotaBeforeReading(t *testing.T) {
	h := newHarness(t, nil)
	failure := errors.New("quota unavailable")
	h.owners.Admission = &alignedSpillQuota{failure: failure}
	stdin := &countingStdinReader{r: strings.NewReader("yes\n")}
	var stdout, stderr bytes.Buffer
	streams := commandprogram.Streams{Input: io.NopCloser(stdin), Output: &stdout, Error: &stderr}
	_, err := invokeSearch(h.owners, h.t.Context(), h.tc, mustPaths(h.t, h), h.dispatch, requestFor(h, "grep", "-T", "yes"), streams)
	if !errors.Is(err, failure) || stdout.Len() != 0 {
		t.Fatalf("quota failure escaped %q %v", stdout.String(), err)
	}
	if stdin.reads != 0 {
		t.Fatalf("stdin was read %d times before quota refusal, want 0", stdin.reads)
	}
}

func TestGrepAlignedStdinHonorsLabel(t *testing.T) {
	h := newHarness(t, nil)
	h.owners.Admission = &alignedSpillQuota{maximum: 64}
	h.owners.overrides = map[string]int64{"spill_bytes": 64}
	h.exec("yes\nno\n", "grep", "-T", "-H", "-n", "--label=custom.txt", "yes").expect(t, "aligned label", "custom.txt:1:\tyes\n", "", 0)
}

func TestGrepWithoutMatchIgnoresBinaryStdin(t *testing.T) {
	cases := []struct {
		name   string
		stdin  string
		argv   []string
		stdout string
		status int
	}{
		{name: "nul on matching line", stdin: "alpha\x00beta\n", argv: []string{"grep", "-I", "alpha"}, stdout: "", status: 1},
		{name: "nul before matching line", stdin: "\x00\nalpha\n", argv: []string{"grep", "-I", "alpha"}, stdout: "", status: 1},
		{name: "nul after matching line", stdin: "alpha\n\x00beta\n", argv: []string{"grep", "-I", "alpha"}, stdout: "", status: 1},
		{name: "count with nul after match", stdin: "alpha\n\x00beta\n", argv: []string{"grep", "-I", "-c", "alpha"}, stdout: "0\n", status: 1},
		{name: "files-with-matches with nul", stdin: "alpha\n\x00beta\n", argv: []string{"grep", "-I", "-l", "alpha"}, stdout: "", status: 1},
		{name: "quiet with nul", stdin: "alpha\n\x00beta\n", argv: []string{"grep", "-I", "-q", "alpha"}, stdout: "", status: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.exec(tc.stdin, tc.argv...).expect(t, tc.name, tc.stdout, "", tc.status)
		})
	}
}

type evictingAlignedQuota struct {
	free    int64
	older   int64
	held    int64
	evicted int
}

func (q *evictingAlignedQuota) ReserveFreeSpill(_ context.Context, n int64) (func(), error) {
	if q.held+n > q.free {
		return nil, &toolcontract.ProgramMemoryLimitError{LimitID: "session_spill_bytes", Maximum: q.free, Observed: q.held + n}
	}
	q.held += n
	return func() { q.held -= n }, nil
}

func (q *evictingAlignedQuota) ReserveSpill(_ context.Context, n int64) (func(), error) {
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

func (q *evictingAlignedQuota) NewSpillHold() tooloutput.SpillHold {
	return testutil.NewSpillHold(q.ReserveSpill, q.ReserveFreeSpill)
}

func TestGrepAlignedShortPipePreservesOlderOutputAndLargePipeMakesRoom(t *testing.T) {
	for _, tc := range []struct {
		name        string
		input       string
		wantStdout  string
		wantEvicted int
	}{
		{name: "short_pipe_keeps_older", input: "yes\nno\n", wantStdout: "1:\tyes\n", wantEvicted: 0},
		{name: "large_pipe_evicts_older", input: "yes\n" + strings.Repeat("no\n", 40), wantStdout: "  1:\tyes\n", wantEvicted: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, nil)
			quota := &evictingAlignedQuota{free: 64, older: 128 << 10}
			h.owners.Admission = quota
			h.owners.overrides = map[string]int64{"spill_bytes": 256 << 10}
			memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 1 << 20, State: 1 << 20})
			testutil.FailErr(t, "toolcontract.NewProgramMemory failed", err)
			h.owners.Revisions.Memory = memory

			result := h.exec(tc.input, "grep", "-T", "-n", "yes")
			result.expect(t, "aligned prefixes", tc.wantStdout, "", 0)
			if quota.evicted != tc.wantEvicted {
				t.Fatalf("evicted = %d, want %d", quota.evicted, tc.wantEvicted)
			}
			if quota.held != 0 {
				t.Fatalf("leaked running reservation: held=%d", quota.held)
			}
		})
	}
}
