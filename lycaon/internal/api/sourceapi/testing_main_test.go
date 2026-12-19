package sourceapi

import (
	"context"
	"os"
	"testing"

	"github.com/lycaon/lycaon/internal/repochange"
	anchortestsetup "github.com/lycaon/lycaon/internal/testsetup/anchor"
	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
	guidancetestsetup "github.com/lycaon/lycaon/internal/testsetup/guidance"
)

// TestMain installs process-global test dependencies.
func TestMain(m *testing.M) {
	gittestsetup.Enable()
	guidancetestsetup.Install()
	anchortestsetup.Install()
	// Tests watch roots only through repochangetest. Retiring the unowned
	// registry gives the first tests the same unwatched start as the rest.
	if err := repochange.AcquireWatcherLifetime()(context.Background()); err != nil {
		panic("retire unowned watcher registry: " + err.Error())
	}
	os.Exit(m.Run())
}
