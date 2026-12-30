package promotionstate

import (
	"testing"

	"github.com/lycaon/lycaon/internal/sandbox"
)

func TestReconciliationPathsStayInSession(t *testing.T) {
	s := New()
	registered := func(sid, dir, name string) bool { return len(s.Conflicts(sid, dir, name)) > 0 }
	root := t.TempDir()
	s.SetMergeReconcilePaths("session", "first", []sandbox.ReconcilePath{
		{Root: root, Rel: "a.go"}, {Root: root, Rel: "../escape"}, {Rel: "unknown"},
	})
	if !registered("session", root, "a.go") || registered("session", root, "../escape") ||
		registered("other", root, "a.go") || registered("session", "", "unknown") {
		t.Fatal("reconcile allowance escaped session or root")
	}
	s.Forget("session")
	if registered("session", root, "a.go") {
		t.Fatal("forgotten session retained reconcile allowance")
	}
}
