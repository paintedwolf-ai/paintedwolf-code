package command_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

// TestRefusalStatesWhatItKeptFromStarting runs whole commands: the refusal
// carries the first unstarted statement of the submitted text and their number,
// and none when nothing was left or nothing had run.
func TestRefusalStatesWhatItKeptFromStarting(t *testing.T) {
	f := newAskComposedFixture(t)
	testutil.FailErr(t, "write notes", os.WriteFile(filepath.Join(f.Dir, "notes.txt"), []byte("alpha\n"), 0o644))
	long := "cat " + strings.Repeat("notes.txt ", 20)
	for _, tc := range []struct {
		name, command, first string
		count                any
		said                 bool
	}{
		{"sequence", "cat notes.txt; mkdir new; wc -l notes.txt; pwd", "wc -l notes.txt", 2, true},
		{"newlines", "cat notes.txt\nmkdir new\nwc -l notes.txt", "wc -l notes.txt", 1, true},
		{"long statement", "cat notes.txt\nmkdir new\n" + long, "cat notes.txt", 1, true},
		{"last statement", "cat notes.txt; mkdir new", "", nil, false},
		{"nothing ran", "mkdir new; wc -l notes.txt", "wc -l notes.txt", 1, false},
		{"evaluated text", "cat notes.txt; eval 'mkdir new; wc -l notes.txt'", "wc -l notes.txt", 1, true},
		{"joined job", "cat notes.txt; { mkdir new; wc -l notes.txt; } & wait", "wc -l notes.txt", 1, true},
		{"one of the joined jobs refused", "for d in a b; do { [[ $d = a ]] || mkdir new; cat notes.txt; } & done; wait", "", nil, false},
		{"one joined job refused beside another", "{ mkdir new; wc -l notes.txt; } & cat notes.txt & wait %2; wait %1", "wc -l notes.txt", 1, true},
		{"joined call of a function that ran", "run() { [[ $1 = go ]] || mkdir new; cat notes.txt; }; run go; run x & wait", "", nil, false},
		{"text evaluated twice", "for d in a b; do eval '[[ $d = a ]] || mkdir new; cat notes.txt'; done", "", nil, false},
		{"exit trap", "trap 'wc -l notes.txt' EXIT; cat notes.txt; mkdir new", "wc -l notes.txt", 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := f.Call(t, t.Context(), tc.command)
			testutil.FailErr(t, "call", err)
			out := decodeOutcome(t, raw)
			if out.Refusal == nil {
				t.Fatalf("no refusal: %+v", out)
			}
			if got := out.Refusal.Details["program_unstarted"]; fmt.Sprint(got) != fmt.Sprint(tc.count) {
				t.Errorf("count = %v, want %v:\n%s", got, tc.count, out.Refusal.Feedback)
			}
			first, _ := out.Refusal.Details["program_unstarted_first"].(string)
			if !strings.HasPrefix(first, tc.first) || (tc.first == "") != (first == "") || len(first) > 90 {
				t.Errorf("first = %q, want %q", first, tc.first)
			}
			if first != "" && strings.Contains(out.Refusal.Feedback, first) != tc.said {
				t.Errorf("feedback names %q: want %t:\n%s", first, tc.said, out.Refusal.Feedback)
			}
		})
	}
}

// TestJobResultStatesItsOwnRest covers a job the program does not wait for:
// its own result names what its refusal left.
func TestJobResultStatesItsOwnRest(t *testing.T) {
	f := newAskComposedFixture(t)
	_, err := f.Call(t, t.Context(), "{ mkdir new; pwd; cat notes.txt; } & pwd")
	testutil.FailErr(t, "call", err)
	jobs := f.Background.LedgerJobs(f.Session)
	if len(jobs) != 1 {
		t.Fatalf("background jobs = %+v", jobs)
	}
	_, _, err = f.Background.Lifecycle.Wait(t.Context(), f.Session, jobs[0].Handle)
	testutil.FailErr(t, "wait for the job", err)
	snapshot, err := f.Background.Output.ReadCommandOutput(t.Context(), f.Session, jobs[0].Handle, 0)
	testutil.FailErr(t, "read the job", err)
	if want := (bgprocess.UnstartedStatements{First: "pwd", Count: 2}); snapshot.Unstarted != want {
		t.Fatalf("the job names %+v, want %+v", snapshot.Unstarted, want)
	}
}
