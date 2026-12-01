package policyindex

import (
	"testing"

	anchortestsetup "github.com/lycaon/lycaon/internal/testsetup/anchor"
	"github.com/lycaon/lycaon/internal/testutil/resourceguard"
)

func TestMain(m *testing.M) {
	anchortestsetup.Install()
	resourceguard.VerifyNoLeaks(m, nil)
}
