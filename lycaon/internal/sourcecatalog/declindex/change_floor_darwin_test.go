//go:build darwin

package declindex

// macOS shows a store through a mapping only once it is flushed.
const mappedWritersVisible = false

var changeFloorTestDirs = []string{""}

const unmeasuredFile = "/dev/null"
