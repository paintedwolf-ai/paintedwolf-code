package workerrecords_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/workerrecords"
)

func TestResultDispositionPrefersChangeStateThenChangesThenAccounting(t *testing.T) {
	for _, tc := range []struct {
		change          string
		changed         bool
		accounted, want string
	}{
		{workerrecords.ChangeLanded, true, "t", workerrecords.ChangeLanded},
		{"", true, "t", workerrecords.ResultOpen},
		{"", false, "t", workerrecords.ResultAccounted},
		{"", false, "", workerrecords.ResultUnaccounted},
	} {
		if got := workerrecords.ResultDisposition(tc.change, tc.changed, tc.accounted); got != tc.want {
			t.Errorf("ResultDisposition(%q, %v, %q) = %q, want %q", tc.change, tc.changed, tc.accounted, got, tc.want)
		}
	}
}
