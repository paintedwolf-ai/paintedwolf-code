package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/agentdef"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func TestBundledAgentProfiles(t *testing.T) {
	profiles, err := agentdef.LoadEffective()
	contractcheck.FailErr(t, "load agent profiles", err)
	if len(profiles) == 0 {
		t.Fatal("the stock catalog has no agent profiles")
	}
}
