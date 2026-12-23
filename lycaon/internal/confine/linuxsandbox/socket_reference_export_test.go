//go:build linux

package linuxsandbox

// SetSocketConnectPauseForTest synchronizes the real supervisor without adding
// any serialized plan field or production configuration entry point.
func SetSocketConnectPauseForTest(pause func()) func() {
	var next *func()
	if pause != nil {
		next = &pause
	}
	prev := socketConnectPauseHook.Swap(next)
	return func() { socketConnectPauseHook.Store(prev) }
}
