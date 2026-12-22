package inject_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil/testpath"
)

func testConfigRoot(t *testing.T) string {
	t.Helper()
	return testpath.ModuleRoot()
}
