package promotionstate

import "testing"

func TestReconciliationPathsStayInSession(t *testing.T) {
	s := New()
	s.SetMergeReconcilePaths("session", []string{"./a.go", "a.go", "../escape"})
	if !s.Allowed("session", "a.go") || s.Allowed("session", "../escape") || s.Allowed("other", "a.go") {
		t.Fatal("reconcile allowance escaped session/path")
	}
	s.Forget("session")
	if s.Allowed("session", "a.go") {
		t.Fatal("forgotten session retained reconcile allowance")
	}
}
