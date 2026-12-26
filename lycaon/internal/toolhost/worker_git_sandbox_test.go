package toolhost

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// When the host cannot take over what a worker's Git wrote, the worker learns that its command took
// effect and what to do, and the work is kept once a person has put the repository right.
func TestAWorkerLearnsThatItsObjectsWereNotKept(t *testing.T) {
	w := newWorkerFolder(t, false)
	deep := strings.Repeat("a/", 70) + "b"
	outcome, _ := w.program.RunToCompletion(t, "git switch -q -c "+deep)
	if outcome.Status == 0 || outcome.Refusal == nil || outcome.Refusal.Code != policycode.GitObjectsNotKept.String() {
		t.Fatalf("a branch the host cannot read: %+v refusal %+v", outcome, outcome.Refusal)
	}
	if head := strings.TrimSpace(gittest.Run(t, w.root, "rev-parse", "HEAD")); !strings.Contains(outcome.Refusal.Feedback, head) {
		t.Fatalf("the refusal does not name commit %s: %+v", head, outcome.Refusal)
	}
	if got := strings.TrimSpace(gittest.Run(t, w.root, "symbolic-ref", "--short", "HEAD")); got != deep {
		t.Fatalf("the worker is on branch %q, although the refusal says the command took effect", got)
	}
	// Commands that only read have nothing to hand over.
	w.run("git clean -n; git log --format=%s -1; git stash list")
	gittest.Run(t, w.root, "branch", "-m", "short")
	w.run("git switch -q -c next")
}
