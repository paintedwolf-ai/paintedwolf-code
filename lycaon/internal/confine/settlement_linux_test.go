package confine

import (
	"os"
	"os/exec"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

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
			want := 0
			if tc.report {
				want = 3
				fd, err := syscall.Dup(int(output.Fd()))
				testutil.FailErr(t, "duplicate helper writer", err)
				writeSettlement(fd, want, tc.code, tc.sig)
			}
			code, sig := finish(137, syscall.SIGKILL)
			if code != tc.code || sig != tc.sig || SettledProcesses(engine) != want {
				t.Fatalf("target status = %d/%v, want %d/%v and count %d", code, sig, tc.code, tc.sig, want)
			}
		})
	}
}
