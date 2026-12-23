package descriptors

import (
	"errors"
	"golang.org/x/sys/windows"
	"unsafe"
)

// ProcessHandleGauge is the runtime gauge name for native process handles.
const ProcessHandleGauge = "process_handles"

const watchReservesProcessSlots = true

var processHandleCount = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetProcessHandleCount")

// ObserveNative reads the current process handles from the operating system.
func ObserveNative() Observation {
	var count uint32
	ok, _, _ := processHandleCount.Call(uintptr(windows.CurrentProcess()), uintptr(unsafe.Pointer(&count)))
	return Observation{limit: policyCeiling, Count: int(count), Available: ok != 0}
}
func platformLimit(err error) Limit {
	if errors.Is(err, windows.ERROR_TOO_MANY_OPEN_FILES) || errors.Is(err, windows.WSAEMFILE) {
		return ProcessLimit
	}
	return NoLimit
}
