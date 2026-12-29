package sizebudget

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestBasePolicyErrorsOnInvalidBaseCommit(t *testing.T) {
	dir := t.TempDir()
	gittest.Init(t, dir)
	_, ok, _, err := BasePolicy(dir, "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef", "policy.json", func([]byte) (Policy, error) {
		return Policy{}, nil
	})
	if err == nil {
		t.Fatalf("BasePolicy with nonexistent base commit returned err=nil (ok=%v), want error", ok)
	}
}
