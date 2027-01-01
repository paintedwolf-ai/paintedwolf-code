//go:build unix

package command_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A receipt lists each failure once, at the command that failed, while the
// program's record keeps every execution and its status.
func TestReceiptListsEachFailureAtTheCommandThatFailed(t *testing.T) {
	const fails = "external -- /bin/sh -c 'printf reason; exit 4'"
	for _, c := range []struct {
		name, source     string
		failed           []string
		recorded, status int
	}{
		{"single command", fails, []string{fails}, 1, 4},
		{"pipeline", fails + " | cat", []string{fails}, 2, 4},
		{"checked pipeline", fails + " | verify", []string{fails}, 3, 4},
		{"longer checked pipeline", fails + " | cat | verify", []string{fails}, 3, 4},
		{"check of a group", "{ " + fails + "; printf later; } | verify", []string{fails}, 3, 4},
		{"two failures in one pipeline", fails + " | grep absent", []string{"grep absent", fails}, 3, 1},
		{"failure beside a checked pipeline", "grep absent /dev/null; " + fails + " | verify", []string{fails, "grep absent /dev/null"}, 4, 4},
		{"check of its own beside a failure", "{ " + fails + "; verify; } | cat", []string{fails, "verify"}, 3, 3},
		{"stage after a failed check", fails + " | verify | grep absent", []string{fails, "grep absent"}, 4, 1},
		{"reader that has enough", "external -- /usr/bin/yes y | head -1", nil, 1, 0},
		{"pipeline that passes", "printf ok | verify", nil, 0, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newCheckFixture(t, "exit 3")
			result := f.check(t, c.source)
			var failed []string
			for _, execution := range result.NonzeroExecutions {
				failed = append(failed, strings.TrimSuffix(c.source[execution.Span.StartByte:execution.Span.EndByte], ";"))
				if execution.StatusCode == nil || *execution.StatusCode == 0 || !execution.OwnerInvoked || execution.DetailRef == "" {
					t.Errorf("failure without its facts: %+v", execution)
				}
			}
			slices.Sort(failed)
			slices.Sort(c.failed)
			if result.Status != c.status || result.OmittedNonzeroExecutions != 0 || !slices.Equal(failed, c.failed) {
				t.Errorf("status %d, listed %q and %d more, want %q", result.Status, failed, result.OmittedNonzeroExecutions, c.failed)
			}
			page, err := f.Recorder.ReadProgramPage(t.Context(), f.Session, result.ProgramID, "", 50)
			testutil.FailErr(t, "read the program's record", err)
			recorded := 0
			for _, execution := range page.Executions {
				if execution.StatusCode != nil && *execution.StatusCode != 0 {
					recorded++
				}
			}
			if recorded != c.recorded {
				t.Errorf("the record holds %d nonzero executions, want %d", recorded, c.recorded)
			}
		})
	}
}
