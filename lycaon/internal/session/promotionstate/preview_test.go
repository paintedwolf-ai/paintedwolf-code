package promotionstate

import (
	"testing"

	"github.com/lycaon/lycaon/internal/sandbox"
)

func TestReconciliationPathsStayInSession(t *testing.T) {
	s := New()
	root := t.TempDir()
	s.SetMergeReconcilePaths("session", "first", []sandbox.ReconcilePath{
		{Root: root, Rel: "a.go"}, {Root: root, Rel: "../escape"}, {Rel: "unknown"},
	})
	if !s.Allowed("session", root, "a.go") || s.Allowed("session", root, "../escape") ||
		s.Allowed("other", root, "a.go") || s.Allowed("session", "", "unknown") {
		t.Fatal("reconcile allowance escaped session or root")
	}
	s.Forget("session")
	if s.Allowed("session", root, "a.go") {
		t.Fatal("forgotten session retained reconcile allowance")
	}
}
