//go:build darwin

package confinetest

/*
#include <stdint.h>
#include <stdlib.h>
#include <unistd.h>
#include <sys/types.h>

extern int sandbox_check(pid_t pid, const char *operation, int type, ...);

// Values from <sandbox.h>: filter types and NO_REPORT flag so probes do not
// emit noisy sandbox violation logs while querying kernel policy.
enum {
	pw_sandbox_filter_none        = 0,
	pw_sandbox_filter_path        = 1,
	pw_sandbox_filter_global_name = 2,
	pw_sandbox_check_no_report    = 0x40000000,
};

static int pw_sandbox_check_none(const char *op) {
	return sandbox_check(getpid(), op, pw_sandbox_filter_none | pw_sandbox_check_no_report);
}

static int pw_sandbox_check_path(const char *op, const char *path) {
	return sandbox_check(getpid(), op, pw_sandbox_filter_path | pw_sandbox_check_no_report, path);
}

static int pw_sandbox_check_global_name(const char *op, const char *name) {
	return sandbox_check(getpid(), op, pw_sandbox_filter_global_name | pw_sandbox_check_no_report, name);
}
*/
import "C"

import (
	"fmt"
	"unsafe"
)

// SandboxCheckDenied reports whether the active Seatbelt sandbox denies op
// for the current process. Unconfined processes always return false.
func SandboxCheckDenied(op string) (bool, error) {
	cOp := C.CString(op)
	defer C.free(unsafe.Pointer(cOp))
	rc := C.pw_sandbox_check_none(cOp)
	if rc < 0 {
		return false, fmt.Errorf("sandbox_check(%q): rc=%d", op, int(rc))
	}
	return rc > 0, nil
}

// SandboxCheckPathDenied reports whether the active Seatbelt sandbox denies op
// on path for the current process. Unconfined processes always return false.
func SandboxCheckPathDenied(op, path string) (bool, error) {
	cOp := C.CString(op)
	defer C.free(unsafe.Pointer(cOp))
	cPath := C.CString(path)
	defer C.free(unsafe.Pointer(cPath))
	rc := C.pw_sandbox_check_path(cOp, cPath)
	if rc < 0 {
		return false, fmt.Errorf("sandbox_check(%q, path=%q): rc=%d", op, path, int(rc))
	}
	return rc > 0, nil
}

// SandboxCheckGlobalNameDenied reports whether the active Seatbelt sandbox
// denies op for Mach global service name. Unconfined processes always return false.
func SandboxCheckGlobalNameDenied(op, name string) (bool, error) {
	cOp := C.CString(op)
	defer C.free(unsafe.Pointer(cOp))
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))
	rc := C.pw_sandbox_check_global_name(cOp, cName)
	if rc < 0 {
		return false, fmt.Errorf("sandbox_check(%q, global-name=%q): rc=%d", op, name, int(rc))
	}
	return rc > 0, nil
}
