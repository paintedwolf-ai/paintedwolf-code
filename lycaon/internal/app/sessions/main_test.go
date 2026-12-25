package sessions

import (
	"os"
	"testing"

	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	guidancetestsetup "github.com/lycaon/lycaon/internal/testsetup/guidance"
)

func TestMain(m *testing.M) {
	guidancetestsetup.Install()
	releaseWatchers := repochangetest.Suite()
	code := m.Run()
	releaseWatchers()
	os.Exit(code)
}
