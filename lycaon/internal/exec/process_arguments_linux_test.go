package exec

import (
	"os"
	"strconv"
)

func processArguments(pid int) []byte {
	arguments, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	return arguments
}
