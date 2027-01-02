package database

import (
	"os"
	"testing"

	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
	guidancetestsetup "github.com/lycaon/lycaon/internal/testsetup/guidance"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func TestMain(m *testing.M) {
	contractcheck.Setup()
	gittestsetup.Enable()
	guidancetestsetup.Install()
	os.Exit(m.Run())
}
