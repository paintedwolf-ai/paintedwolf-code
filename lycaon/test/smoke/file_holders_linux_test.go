package smoke_test

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// fileHolders lists this user's processes that hold path open.
func fileHolders(t *testing.T, path string) []int {
	t.Helper()
	path, err := filepath.EvalSymlinks(path)
	testutil.FailErr(t, "resolve held file", err)
	links, err := filepath.Glob("/proc/[0-9]*/fd/*")
	testutil.FailErr(t, "list open descriptors", err)
	var pids []int
	for _, link := range links {
		if target, err := os.Readlink(link); err != nil || target != path {
			continue
		}
		pid, err := strconv.Atoi(strings.Split(link, "/")[2])
		testutil.FailErr(t, "read holder pid", err)
		pids = append(pids, pid)
	}
	slices.Sort(pids)
	return slices.Compact(pids)
}
