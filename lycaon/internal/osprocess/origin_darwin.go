//go:build darwin && cgo

package osprocess

/*
#include <libproc.h>
#include <errno.h>

// Public SDK headers omit the 56-byte PROC_PIDUNIQIDENTIFIERINFO layout.
struct pw_identity {
 unsigned char uuid[16];
 uint64_t unique_id, parent_unique_id;
 int32_t version, parent_version;
 uint64_t reserved[2];
};
_Static_assert(sizeof(struct pw_identity) == 56, "process identity ABI");
static int pw_identity_read(int pid, struct pw_identity *identity) {
 int n = proc_pidinfo(pid, 17, 0, identity, sizeof(*identity));
 return n == sizeof(*identity) ? 0 : (errno ? errno : ENOTSUP);
}
*/
import "C"

import "syscall"

// KernelIdentity is what the kernel itself tells one process from another by. No
// two processes of a boot share an ID.
type KernelIdentity struct {
	ID uint64
	// StartedBy is the process that started this one, also once that has ended.
	StartedBy uint64
	// Version changes when the process runs another program.
	Version uint32
}

// ReadKernelIdentity reads the identity of pid.
func ReadKernelIdentity(pid int) (KernelIdentity, error) {
	var identity C.struct_pw_identity
	if code := C.pw_identity_read(C.int(pid), &identity); code != 0 {
		return KernelIdentity{}, syscall.Errno(code)
	}
	return KernelIdentity{ID: uint64(identity.unique_id), StartedBy: uint64(identity.parent_unique_id), Version: uint32(identity.version)}, nil
}

// Origin returns the kernel's ID for inc and for the process that started it.
func (inc Incarnation) Origin() (id, startedBy uint64, ok bool) {
	identity, err := ReadKernelIdentity(inc.PID)
	if err != nil {
		return 0, 0, false
	}
	// Read after the identity, so a later process with this PID never matches.
	start, ok := StartTime(inc.PID)
	return identity.ID, identity.StartedBy, ok && start == inc.Start
}
