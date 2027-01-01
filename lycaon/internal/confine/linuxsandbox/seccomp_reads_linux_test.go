//go:build linux

package linuxsandbox

import (
	"encoding/binary"
	"testing"

	"golang.org/x/net/bpf"
	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Opens that only read, and program starts, reach the supervisor only while a
// path rule needs them to.
func TestSeccompProgramMediatesReadsForPathRules(t *testing.T) {
	t.Parallel()
	const allow, notify = int(unix.SECCOMP_RET_ALLOW), int(unix.SECCOMP_RET_USER_NOTIF)
	for _, tc := range []struct {
		name           string
		nr, flags      uint32
		without, reads int
	}{
		{"read", unix.SYS_OPENAT, 0, allow, notify},
		{"read a folder", unix.SYS_OPENAT, unix.O_DIRECTORY | unix.O_CLOEXEC, allow, notify},
		{"handle", unix.SYS_OPENAT, unix.O_PATH | unix.O_NOFOLLOW, allow, allow},
		{"write", unix.SYS_OPENAT, unix.O_WRONLY, notify, notify},
		{"unnamed file", unix.SYS_OPENAT, unix.O_TMPFILE | unix.O_RDWR, allow, allow},
		{"start", unix.SYS_EXECVE, 0, allow, notify},
		{"start by handle", unix.SYS_EXECVEAT, 0, allow, notify},
	} {
		for reads, want := range map[bool]int{false: tc.without, true: tc.reads} {
			raw, err := seccompProgram(reads)
			testutil.FailErr(t, "seccompProgram failed", err)
			insts, _ := bpf.Disassemble(raw)
			vm, err := bpf.NewVM(insts)
			testutil.FailErr(t, "bpf.NewVM failed", err)
			data := make([]byte, 64)
			binary.BigEndian.PutUint32(data[seccompDataNr:], tc.nr)
			binary.BigEndian.PutUint32(data[seccompDataArch:], nativeAuditArch)
			binary.BigEndian.PutUint32(data[seccompArgLow(2):], tc.flags)
			if got, err := vm.Run(data); err != nil || got != want {
				t.Errorf("%s with reads=%v: %#x %v, want %#x", tc.name, reads, got, err, want)
			}
		}
	}
}
