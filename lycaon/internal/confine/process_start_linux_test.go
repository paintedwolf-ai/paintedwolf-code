//go:build linux

package confine

import (
	"os"
	"os/exec"
	"reflect"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

func TestLinuxNativeArgumentBudgetUsesInheritedStackAndPageFloor(t *testing.T) {
	for _, c := range []struct {
		stack      uint64
		page, want int
	}{{8 << 20, 4096, 2 << 20}, {1 << 20, 4096, 256 << 10}, {0, 4096, 128 << 10}, {^uint64(0), 4096, 6 << 20}, {0, 65536, 2 << 20}} {
		if got := linuxArgumentBudget(c.stack, c.page); got != c.want {
			t.Fatalf("native vector allowance got%d want%d", got, c.want)
		}
	}
	var stack unix.Rlimit
	testutil.FailErr(t, "observe inherited stack bound", unix.Getrlimit(unix.RLIMIT_STACK, &stack))
	got, err := nativeArgumentBudget()
	testutil.FailErr(t, "derive native vector allowance", err)
	if got != linuxArgumentBudget(stack.Cur, os.Getpagesize()) {
		t.Fatal("native allowance does not match inherited kernel facts")
	}
}

// A hard stop can reach the outer helper after its target has finished.
// Preserve the target's own exit and count. Without a report the observed
// signal is the only available outcome, even if the writer is still open.
func TestSupervisorReceivesTargetSettlementBeforeHelperExit(t *testing.T) {
	for _, tc := range []struct {
		name   string
		report bool
		code   int
		sig    syscall.Signal
	}{
		{"clean", true, 0, 0},
		{"nonzero", true, 23, 0},
		{"signal", true, 143, syscall.SIGTERM},
		{"forced", true, 137, syscall.SIGKILL},
		{"unreported", false, 137, syscall.SIGKILL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := &exec.Cmd{Args: []string{"self", helperFlag}}
			if ReportsSettlement(engine) {
				t.Fatal("arguments alone established a settlement channel")
			}
			writer, pipe := openSettlePipe(Confinement{})
			if pipe == nil {
				t.Fatal("no settlement pipe")
			}
			defer bindSettlePipe(engine, pipe)()
			if !ReportsSettlement(engine) {
				t.Fatal("lost settlement channel")
			}
			helper := &exec.Cmd{Args: engine.Args, ExtraFiles: []*os.File{nil, nil, nil, writer}}
			finish, err := RelaySettlement(helper)
			testutil.FailErr(t, "relay", err)
			output := helper.ExtraFiles[helperSettleFD-helperProfileFD]
			defer func() { _ = output.Close() }()
			var want osprocess.Ended
			if tc.report {
				want = osprocess.Ended{Count: 3, Names: []string{"node", "sleep"}}
				fd, err := syscall.Dup(int(output.Fd()))
				testutil.FailErr(t, "duplicate helper writer", err)
				writeSettlement(fd, want, tc.code, tc.sig)
			}
			code, sig := finish(137, syscall.SIGKILL)
			ended := SettledProcesses(engine)
			if code != tc.code || sig != tc.sig || !reflect.DeepEqual(ended, want) {
				t.Fatalf("target status = %d/%v, want %d/%v and ended %v", code, sig, tc.code, tc.sig, want)
			}
		})
	}
}
