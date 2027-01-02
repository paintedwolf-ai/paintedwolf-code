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

// A construct can end with a status of its own after a failure inside it was
// handled. Each status a failure ended with is listed, however it came about.
func TestReceiptListsEveryStatusAFailureEndedWith(t *testing.T) {
	const handled = "grep absent /dev/null || true; "
	for name, source := range map[string]string{
		"subshell":                "( " + handled + "exit 3 )",
		"subshell, same failure":  "( grep absent /dev/null )",
		"substitution":            "v=$( " + handled + "exit 3 )",
		"function":                "check() { " + handled + "return 3; }; check",
		"eval":                    "check() { eval '" + handled + "return 3'; }; check",
		"pipeline of a group":     "{ " + handled + "exit 3; } | cat",
		"background job":          "( " + handled + "exit 3 ) & wait $!",
		"subshell in a subshell":  "( ( " + handled + "exit 3 ); exit 5 )",
		"subshell in a pipeline":  "( " + handled + "exit 3 ) | cat",
		"loop inside a subshell":  "( for i in 1 2; do " + handled + "done; exit 3 )",
		"condition in a subshell": "( if grep absent /dev/null; then :; else exit 3; fi )",
	} {
		t.Run(name, func(t *testing.T) {
			f := newCheckFixture(t, "exit 0")
			result := f.check(t, source)
			if result.Status == 0 || result.OmittedNonzeroExecutions != 0 {
				t.Fatalf("status %d, %d failures not listed", result.Status, result.OmittedNonzeroExecutions)
			}
			var listed, recorded []int
			for _, execution := range result.NonzeroExecutions {
				listed = append(listed, *execution.StatusCode)
			}
			page, err := f.Recorder.ReadProgramPage(t.Context(), f.Session, result.ProgramID, "", 50)
			testutil.FailErr(t, "read the program's record", err)
			for _, execution := range page.Executions {
				if execution.StatusCode != nil && *execution.StatusCode != 0 {
					recorded = append(recorded, *execution.StatusCode)
				}
			}
			slices.Sort(listed)
			slices.Sort(recorded)
			if got, want := slices.Compact(listed), slices.Compact(recorded); !slices.Equal(got, want) {
				t.Errorf("listed statuses %v, recorded %v", got, want)
			}
		})
	}
}

// A command whose redirect fails to open lists that failure once, not twice
// (once at the redirect and once at the command that never ran).
func TestReceiptListsAFailedRedirectOnce(t *testing.T) {
	for _, tc := range []struct {
		name   string
		source string
		want   int
	}{
		{"output redirect into missing folder", "echo hi > missing/sub/out.txt", 1},
		{"heredoc redirect into missing folder", "cat <<'EOF' > missing/sub/app.txt\nhello\nEOF", 1},
		{"input redirect from missing file", "cat < missing/in.txt", 1},
		{"two failed redirects in one program", "echo a > missing/a.txt; echo b > missing/b.txt", 2},
		{"bad fd redirect", "echo hi >&9", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCheckFixture(t, "exit 0")
			result := f.check(t, tc.source)
			if result.Status == 0 {
				t.Fatalf("status = 0, want nonzero for %q", tc.source)
			}
			if len(result.NonzeroExecutions) != tc.want || result.OmittedNonzeroExecutions != 0 {
				t.Fatalf("nonzero_executions = %d (omitted=%d), want %d: %+v",
					len(result.NonzeroExecutions), result.OmittedNonzeroExecutions, tc.want, result.NonzeroExecutions)
			}
		})
	}
}
