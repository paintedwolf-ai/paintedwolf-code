package promotion

import (
	"testing"

	anchortestsetup "github.com/lycaon/lycaon/internal/testsetup/anchor"
	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
	guidancetestsetup "github.com/lycaon/lycaon/internal/testsetup/guidance"
	"github.com/lycaon/lycaon/internal/testutil/resourceguard"
	"github.com/lycaon/lycaon/internal/testvolume"
)

func TestMain(m *testing.M) {
	gittestsetup.Enable()
	guidancetestsetup.Install()
	anchortestsetup.Install()
	testvolume.SweepStrays()
	resourceguard.VerifyNoLeaks(m, func() { testvolume.SweepStrays() })
}
