package workerrecords_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/workerrecords"
)

func TestResultDispositionPrefersChangeStateThenFileResultThenAccounting(t *testing.T) {
	for _, tc := range []struct {
		change          string
		fileResult      bool
		accounted, want string
	}{
		{workerrecords.ChangeLanded, true, "t", workerrecords.ChangeLanded},
		{"", true, "t", workerrecords.ResultOpen},
		{"", false, "t", workerrecords.ResultAccounted},
		{"", false, "", workerrecords.ResultUnaccounted},
	} {
		if got := workerrecords.ResultDisposition(tc.change, tc.fileResult, tc.accounted); got != tc.want {
			t.Errorf("ResultDisposition(%q, %t, %q) = %q, want %q", tc.change, tc.fileResult, tc.accounted, got, tc.want)
		}
	}
}
