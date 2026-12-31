package sizebudget

import (
	"testing"

	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func TestBasePolicyErrorsOnInvalidBaseCommit(t *testing.T) {
	root := contractcheck.RepoRoot(t)
	_, ok, _, err := BasePolicy(root, "0000000000000000000000000000000000000000", "policy.json", func([]byte) (Policy, error) {
		return Policy{}, nil
	})
	if err == nil {
		t.Fatalf("BasePolicy with nonexistent base commit returned err=nil (ok=%v), want error", ok)
	}
}
