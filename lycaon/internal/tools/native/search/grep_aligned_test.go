package search

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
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
		if len(input) > 8 {
			result.refused(t, "aligned spill capacity", "COMMAND_LIMIT_EXCEEDED")
		} else {
			result.expect(t, "aligned prefixes", "1:\tyes\n", "", 0)
		}
		if quota.held != 0 || quota.peak != 8 || memory.InUse() != (toolcontract.ProgramMemoryUsage{}) {
			t.Fatalf("held spill %d peak %d memory %+v", quota.held, quota.peak, memory.InUse())
		}
	}
}
func TestGrepAlignedStdinRefusesQuotaBeforeReading(t *testing.T) {
	h := newHarness(t, nil)
	failure := errors.New("quota unavailable")
	h.owners.Admission = &alignedSpillQuota{failure: failure}
	result := h.exec("yes\n", "grep", "-T", "yes")
	if !errors.Is(result.err, failure) || result.stdout != "" {
		t.Fatalf("quota failure escaped %q %v", result.stdout, result.err)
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
