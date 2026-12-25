//go:build darwin

package declindex

import (
	"testing"
	"time"
)

// changeClock reads the clock that stamps a change.
func changeClock(*testing.T) int64 { return time.Now().UnixNano() }

// macOS shows a store through a mapping only once it is flushed.
const mappedWritersVisible = false

var changeFloorTestDirs = []string{""}
