package pathrule

import (
	"path/filepath"
	"testing"
)

// A rule that denies wins over one that asks, and the person's approval of a
// folder opens only what the rule that asked covers.
func TestClosedKeepsWhatTheApprovalDidNotOpen(t *testing.T) {
	root := t.TempDir()
	at := func(rel string) string { return filepath.Join(root, rel) }
	closed := Close([]Rule{
		{Below: root, Pattern: "box/private", Named: "box/private", Asks: true},
		{Below: root, Pattern: "box/private/key", Named: "box/private/key"},
	})
	holds := func(c *Closed, rel string, want string) {
		t.Helper()
		if rule, held := c.At(at(rel), Write); rule.Named != want || held != (want != "") {
			t.Errorf("%s is held by %q, want %q", rel, rule.Named, want)
		}
	}
	holds(closed, "box/open", "")
	holds(closed, "box/private/plan", "box/private")
	holds(closed, "box/private/key", "box/private/key")
	opened := closed.Open(at("box/private"), Write)
	holds(opened, "box/private/plan", "")
	holds(opened, "box/private/key", "box/private/key")
	if !closed.Below(at("box")) || closed.Below(at("other")) {
		t.Errorf("below box %t, below other %t", closed.Below(at("box")), closed.Below(at("other")))
	}
	if Close(nil).Below(root) {
		t.Error("a call without rules has a closed place")
	}
}
