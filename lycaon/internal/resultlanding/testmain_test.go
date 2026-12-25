package resultlanding

import (
	"testing"

	anchortestsetup "github.com/lycaon/lycaon/internal/testsetup/anchor"
	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
	"github.com/lycaon/lycaon/internal/testutil/resourceguard"
)

func TestMain(m *testing.M) {
	gittestsetup.Enable()
	anchortestsetup.Install()
	resourceguard.VerifyNoLeaks(m, nil)
}
