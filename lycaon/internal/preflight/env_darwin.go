//go:build darwin

package preflight

import (
	"context"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/hostos"
)

// osComponent names the compared system version in floor verdicts.
const osComponent = "macos"

// osProductVersion reports the macOS product version.
var osProductVersion = func() (string, error) {
	return hostos.Host{}.Version(context.Background())
}

// Darwin has no glibc, so the version probe has no C library to compare.
var libcVersion func() (string, error)

// freeBytes reports space available to an unprivileged user on path's volume.
// Bavail (not Bfree) is what the user can actually write.
func freeBytes(path string) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil
}
