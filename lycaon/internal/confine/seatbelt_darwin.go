//go:build darwin

package confine

/*
#include <stdint.h>
#include <stdlib.h>
#include <unistd.h>
#include <sys/types.h>

// Direct declarations keep compiler attributes out of the binding.
extern int sandbox_init_with_parameters(
    const char *profile,
    uint64_t flags,
    const char *const parameters[],
    char **errorbuf);
extern void sandbox_free_error(char *errorbuf);

static int confine_sandbox_init(const char *profile, char **params, char **errorbuf) {
    return sandbox_init_with_parameters(profile, 0, (const char *const *)params, errorbuf);
}

// A null operation reports current sandbox membership.
extern int sandbox_check(pid_t pid, const char *operation, int type, ...);

static int confine_is_sandboxed(void) {
    return sandbox_check(getpid(), 0, 0);
}
*/
import "C"

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"unsafe"
)

// Available reports whether per-command confinement is enforced.
func Available() bool { return true }

// SupportedRoutes captures the routes admitted by the current platform boundary.
func SupportedRoutes() RouteSupport {
	return RouteSupport{ProcessSandbox: true, UnixSocketGrants: true, UnixDatagrams: true, DirectIP: true}
}

// The profile applies to the current process.
func applySeatbelt(p sbplProfile) error {
	if len(p.Params)%2 != 0 {
		return fmt.Errorf("seatbelt: odd parameter count %d", len(p.Params))
	}
	if strings.ContainsRune(p.Source, 0) {
		return fmt.Errorf("seatbelt: profile contains NUL byte")
	}
	cProfile := C.CString(p.Source)
	defer C.free(unsafe.Pointer(cProfile))

	ptrSize := unsafe.Sizeof((*C.char)(nil))
	cParams := (**C.char)(C.calloc(C.size_t(len(p.Params)+1), C.size_t(ptrSize)))
	if cParams == nil {
		return fmt.Errorf("seatbelt: parameter allocation failed")
	}
	slots := unsafe.Slice(cParams, len(p.Params)+1)
	defer func() {
		for _, s := range slots {
			if s != nil {
				C.free(unsafe.Pointer(s))
			}
		}
		C.free(unsafe.Pointer(cParams))
	}()
	for i, v := range p.Params {
		if strings.ContainsRune(v, 0) {
			return fmt.Errorf("seatbelt: parameter %d contains NUL byte", i)
		}
		slots[i] = C.CString(v)
	}

	var errBuf *C.char
	//nolint:gocritic // dupSubExpr matches the cgo call expansion, not this source
	if rc := C.confine_sandbox_init(cProfile, cParams, &errBuf); rc != 0 {
		msg := "sandbox_init_with_parameters failed"
		if errBuf != nil {
			msg = C.GoString(errBuf)
			C.sandbox_free_error(errBuf)
		}
		return fmt.Errorf("seatbelt: %s", msg)
	}
	return nil
}

// processSandboxed reads current kernel membership.
func processSandboxed() (member bool, ok bool) {
	rc := C.confine_is_sandboxed()
	if rc < 0 {
		return false, false
	}
	return rc > 0, true
}

// attestConfined requires positive kernel membership.
func attestConfined() error {
	member, ok := processSandboxed()
	if !ok || !member {
		return fmt.Errorf("seatbelt: could not confirm this process is sandboxed " +
			"(sandbox_check) — refusing to run unconfined")
	}
	return nil
}

func confstrDirectory(name C.int) string {
	n := C.confstr(name, nil, 0)
	if n == 0 {
		return ""
	}
	buf := make([]byte, int(n))
	if C.confstr(name, (*C.char)(unsafe.Pointer(&buf[0])), n) != n {
		return ""
	}
	return filepath.Clean(strings.TrimRight(string(buf), "\x00"))
}

var platformUserTemp = sync.OnceValue(func() string { return confstrDirectory(C._CS_DARWIN_USER_TEMP_DIR) })
var platformUserCache = sync.OnceValue(func() string { return confstrDirectory(C._CS_DARWIN_USER_CACHE_DIR) })
