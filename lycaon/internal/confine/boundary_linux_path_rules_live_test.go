//go:build linux

package confine_test

import (
	"os"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A second name that a file had before the program started leads to the same
// file, so a rule that names the file holds there too.
func TestPathRulesHoldAnOlderNameOfTheSameFile(t *testing.T) {
	f := pathRuleFixture{self: requireLiveBoundary(t), project: resolvedDir(t)}
	for _, name := range []string{"closed.txt", "free.txt"} {
		f.put(t, name)
		testutil.FailErr(t, "second name", os.Link(f.at(name), f.at(name+".second")))
	}
	got := f.reach(t, []pathrule.Rule{{Below: "/", Pattern: f.at("closed.txt")}}, []string{"closed.txt.second", "free.txt.second"}, nil, nil)
	for _, way := range []string{"open", "openat2", "by handle", "copied", "started", "written", "read and written", "truncated", "mode"} {
		if answer := got[f.at("closed.txt.second")][way]; answer != "EACCES" {
			t.Errorf("the closed file, %s: %q, want EACCES", way, answer)
		}
		if answer := got[f.at("free.txt.second")][way]; !strings.Contains(answer, "secret") && answer != "changed" {
			t.Errorf("the free file, %s: %q", way, answer)
		}
	}
	if raw, err := os.ReadFile(f.at("closed.txt")); err != nil || !strings.Contains(string(raw), "echo secret") {
		t.Errorf("the closed file changed: %q %v", raw, err)
	}
}
