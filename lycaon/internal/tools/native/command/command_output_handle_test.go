package command

import (
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestMissingCommandHandleRejectNoLiveJob(t *testing.T) {
	reg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	err := missingCommandHandleReject(reg, "sess", "command-1")
	tr := toolrejection.AsToolReject(err)
	if tr == nil || tr.Code != policycode.CommandOutputNoLiveJob {
		t.Fatalf("got %v", err)
	}
	if got, _ := tr.Data["handle"].(string); got != "command-1" {
		t.Fatalf("handle = %q", got)
	}
}

func TestMissingCommandHandleRejectNilRegistry(t *testing.T) {
	err := missingCommandHandleReject(nil, "sess", "command-1")
	tr := toolrejection.AsToolReject(err)
	if tr == nil || tr.Code != policycode.CommandOutputNoLiveJob {
		t.Fatalf("got %v", err)
	}
}

func TestCommandCapacityUsesRefusedAdmission(t *testing.T) {
	err := &bgprocess.AwaitedCapacityError{Limit: 2, Handles: []string{"a", "b"}}
	reject := toolrejection.AsToolReject(commandStartError(err))
	if reject == nil || reject.Code != policycode.CommandConcurrencyCapReached || reject.Data["max_awaited"] != 2 || reject.Data["count"] != 2 {
		t.Fatalf("configured admission facts lost: %+v", reject)
	}
	handles, ok := reject.Data["live_command_handles"].([]string)
	if !ok || len(handles) != 2 || handles[0] != "a" || handles[1] != "b" {
		t.Fatalf("owned admission handles lost: %+v", reject.Data)
	}
}

func TestParseCommandOutputCursorTreatsJSONNumbersAsDecimalText(t *testing.T) {
	for _, tc := range []struct {
		raw  any
		want int64
		ok   bool
	}{
		{nil, 0, true},
		{"42", 42, true},
		{json.Number("42"), 42, true},
		{json.Number("042"), 0, false},
		{"-1", 0, false},
		{json.Number("1e3"), 0, false},
		{int64(7), 7, true},
	} {
		got, err := parseCommandOutputCursor(tc.raw)
		if (err == nil) != tc.ok || (tc.ok && got != tc.want) {
			t.Errorf("parseCommandOutputCursor(%#v) = %d, %v; want %d ok=%t", tc.raw, got, err, tc.want, tc.ok)
		}
	}
}
