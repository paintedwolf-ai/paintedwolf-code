package descriptors

import (
	"errors"
	"golang.org/x/sys/windows"
	"unsafe"
)

var processHandleCount = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetProcessHandleCount")

func nativeSample() observation {
	var count uint32
	ok, _, _ := processHandleCount.Call(uintptr(windows.CurrentProcess()), uintptr(unsafe.Pointer(&count)))
	return observation{limit: policyCeiling, count: int(count), ok: ok != 0}
}
func platformLimit(err error) Limit {
	if errors.Is(err, windows.ERROR_TOO_MANY_OPEN_FILES) || errors.Is(err, windows.WSAEMFILE) {
		return ProcessLimit
	}
	return NoLimit
}
