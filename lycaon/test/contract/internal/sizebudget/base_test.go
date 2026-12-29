package sizebudget

import (
	"os/exec"
	"testing"
)

func TestBasePolicyErrorsOnInvalidBaseCommit(t *testing.T) {
	dir := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v (%s)", err, out)
	}
	_, ok, _, err := BasePolicy(dir, "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef", "policy.json", func([]byte) (Policy, error) {
		return Policy{}, nil
	})
	if err == nil {
		t.Fatalf("BasePolicy with nonexistent base commit returned err=nil (ok=%v), want error", ok)
	}
}
