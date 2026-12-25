package smoke_test

import (
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// fileHolders lists this user's processes that hold path open.
func fileHolders(t *testing.T, path string) []int {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "/usr/sbin/lsof", "-t", "--", path).Output()
	testutil.FailErr(t, "list the file's holders", err)
	var pids []int
	for field := range strings.FieldsSeq(string(out)) {
		pid, err := strconv.Atoi(field)
		testutil.FailErr(t, "read holder pid", err)
		pids = append(pids, pid)
	}
	slices.Sort(pids)
	return pids
}
