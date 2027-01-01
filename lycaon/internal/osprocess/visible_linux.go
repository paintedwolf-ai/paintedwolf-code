//go:build linux

package osprocess

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// EveryoneListed returns nil when a listing can show the processes of every
// user. A /proc mounted with hidepid leaves out others' processes, among them a
// program that changed its user when it started.
func EveryoneListed() error {
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return fmt.Errorf("read how /proc is mounted: %w", err)
	}
	return everyoneListed(string(mounts))
}

func everyoneListed(mountinfo string) error {
	options, mounted := "", false
	for line := range strings.Lines(mountinfo) {
		mount, filesystem, ok := strings.Cut(line, " - ")
		fields, source := strings.Fields(mount), strings.Fields(filesystem)
		if ok && len(fields) > 4 && fields[4] == "/proc" && len(source) > 2 {
			// The last mount on a path covers those before it.
			options, mounted = source[2], source[0] == "proc"
		}
	}
	if !mounted {
		return errors.New("the mount table does not show how /proc is mounted")
	}
	for option := range strings.SplitSeq(options, ",") {
		if mode, set := strings.CutPrefix(option, "hidepid="); set && mode != "0" && mode != "off" {
			return fmt.Errorf("/proc hides the processes of other users (%s)", option)
		}
	}
	return nil
}
