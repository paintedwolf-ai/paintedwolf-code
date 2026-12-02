package webresearch

import (
	guidancetestsetup "github.com/lycaon/lycaon/internal/testsetup/guidance"
	"github.com/lycaon/lycaon/internal/testutil/resourceguard"
	"testing"
)

func TestMain(m *testing.M) {
	guidancetestsetup.Install()
	resourceguard.VerifyNoLeaks(m, nil)
}
