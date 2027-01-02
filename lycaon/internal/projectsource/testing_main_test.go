package projectsource

import (
	"os"
	"testing"

	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
	guidancetestsetup "github.com/lycaon/lycaon/internal/testsetup/guidance"
)

func TestMain(m *testing.M) {
	guidancetestsetup.Install()
	gittestsetup.Enable()
	os.Exit(m.Run())
}
