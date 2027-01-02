//go:build darwin || linux

package toolhost

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/helperprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Each confined command starts this binary several times as a helper, which
// leaves before main. No package that starts earlier may build a large table then.
func TestAHelperStartsWithoutLargeTables(t *testing.T) {
	const limit = 4 << 20
	self, err := os.Executable()
	testutil.FailErr(t, "os.Executable failed", err)
	// Without a profile the helper refuses and exits.
	helper := exec.CommandContext(t.Context(), self, helperprocess.ConfineExec)
	helper.Env = append(os.Environ(), "GODEBUG=inittrace=1")
	var trace bytes.Buffer
	helper.Stderr = &trace
	if err := helper.Run(); err == nil {
		t.Fatal("the helper ran without a profile")
	}
	started := 0
	for line := range strings.Lines(trace.String()) {
		var name string
		var at, clock float64
		var allocated int
		if _, err := fmt.Sscanf(line, "init %s @%f ms, %f ms clock, %d bytes", &name, &at, &clock, &allocated); err != nil {
			continue
		}
		started++
		if allocated > limit {
			t.Errorf("%s allocates %d bytes before the helper runs, limit %d", name, allocated, limit)
		}
	}
	if started == 0 {
		t.Fatalf("no package start was traced:\n%s", trace.String())
	}
}
