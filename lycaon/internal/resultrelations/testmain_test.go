package resultrelations_test

import (
	"testing"

	guidancetestsetup "github.com/lycaon/lycaon/internal/testsetup/guidance"
	"github.com/lycaon/lycaon/internal/testutil/resourceguard"
)

func TestMain(m *testing.M) {
	guidancetestsetup.Install()
	resourceguard.VerifyNoLeaks(m, nil)
}
