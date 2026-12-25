package command

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// TestRefusalStatesWhatItKeptFromStarting runs whole commands: the refusal
// carries the first unstarted statement of the submitted text and their number,
// and none when nothing was left or nothing had run.
func TestRefusalStatesWhatItKeptFromStarting(t *testing.T) {
	f := newAskComposedFixture(t)
	testutil.FailErr(t, "write notes", os.WriteFile(filepath.Join(f.Dir, "notes.txt"), []byte("alpha\n"), 0o644))
	long := "cat notes.txt " + strings.Repeat("notes.txt ", maxUnstartedText/8)
	for _, tc := range []struct {
		name, command, text string
		count, line         any
		said                bool
	}{
		{"sequence", "cat notes.txt; mkdir new; wc -l notes.txt; pwd", "wc -l notes.txt", 2, 1, true},
		{"newlines", "cat notes.txt\nmkdir new\nwc -l notes.txt", "wc -l notes.txt", 1, 3, true},
		{"long statement", "cat notes.txt\nmkdir new\n" + long, "", 1, 3, true},
		{"last statement", "cat notes.txt; mkdir new", "", nil, nil, false},
		{"nothing ran", "mkdir new; wc -l notes.txt", "wc -l notes.txt", 1, 1, false},
		{"evaluated text", "cat notes.txt; eval 'mkdir new; wc -l notes.txt'", "", 1, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := f.Call(t, t.Context(), tc.command)
			testutil.FailErr(t, "call", err)
			out := decodeOutcome(t, raw)
			if out.Refusal == nil {
				t.Fatalf("no refusal: %+v", out)
			}
			for key, want := range map[string]any{"program_unstarted": tc.count, "program_unstarted_line": tc.line} {
				if got := out.Refusal.Details[key]; fmt.Sprint(got) != fmt.Sprint(want) {
					t.Errorf("%s = %v, want %v", key, got, want)
				}
			}
			if got, _ := out.Refusal.Details["program_unstarted_text"].(string); got != tc.text {
				t.Errorf("text = %q, want %q", got, tc.text)
			}
			if tc.text != "" && strings.Contains(out.Refusal.Feedback, tc.text) != tc.said {
				t.Errorf("feedback names %q: want %t:\n%s", tc.text, tc.said, out.Refusal.Feedback)
			}
		})
	}
}
