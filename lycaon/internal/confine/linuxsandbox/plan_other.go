//go:build !linux

package linuxsandbox

type networkTestHooks struct{}

func (networkTestHooks) ensureInitialized() {}
