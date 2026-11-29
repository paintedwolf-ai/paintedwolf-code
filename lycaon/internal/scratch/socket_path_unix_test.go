//go:build darwin || linux

package scratch_test

import (
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/scratch"
	"golang.org/x/sys/unix"
)

func TestDefaultScratchLeavesFortyBytesForUnixSocketNames(t *testing.T) {
	t.Setenv(configdir.EnvDev, "")
	home := "/home/christopher"
	if runtime.GOOS == "darwin" {
		home = "/Users/christopher"
	}
	temp := enginepaths.ProgramTempUnder(enginepaths.SessionScratchUnder(configdir.ChannelConfigRoot(home), scratch.NewName()))
	var addr unix.RawSockaddrUnix
	if remaining := len(addr.Path) - len(temp) - 2; remaining < 40 {
		t.Fatalf("%q leaves %d bytes for a socket relative path", temp, remaining)
	}
}
