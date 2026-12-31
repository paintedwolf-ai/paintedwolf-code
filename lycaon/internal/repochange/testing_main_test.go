package repochange

import (
	"os"
	"testing"

	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
)

func TestMain(m *testing.M) {
	gittestsetup.Enable()
	// Tests share the process streams. Without a suite lease, the first test to
	// release its own would retire them for every test after it.
	AcquireWatcherLifetime()
	os.Exit(m.Run())
}
