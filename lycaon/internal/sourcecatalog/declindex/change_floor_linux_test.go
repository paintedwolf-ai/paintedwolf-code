//go:build linux

package declindex

// Linux tells a reader that a writer or a writable mapping exists.
const mappedWritersVisible = true

// Both measured file systems, whatever the temporary directory is on.
var changeFloorTestDirs = []string{"", "/dev/shm"}

const unmeasuredFile = "/proc/self/status"
