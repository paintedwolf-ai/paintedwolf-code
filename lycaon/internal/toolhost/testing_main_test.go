package toolhost

import (
	"os"
	"testing"

	"github.com/lycaon/lycaon/internal/programtest"
	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
	guidancetestsetup "github.com/lycaon/lycaon/internal/testsetup/guidance"
)

func TestMain(m *testing.M) {
	guidancetestsetup.Install()
	gittestsetup.Enable()
	programtest.SetHostEnvironment()
	os.Exit(m.Run())
}
