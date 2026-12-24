package exec

import (
	"os"
	"strconv"
)

var _ = instrumentTree()

func instrumentTree() bool {
	treeOps = func() sessionOps {
		ops := defaultTreeOps()
		ops.sessionMembers = failingTable(ops.sessionMembers)
		return ops
	}
	return true
}

func processArguments(pid int) []byte {
	arguments, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	return arguments
}
