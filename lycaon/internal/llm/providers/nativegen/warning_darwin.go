//go:build darwin && arm64

package nativegen

import "golang.org/x/sys/unix"

func hostMemoryIdentity() (string, string) {
	machine, err := unix.Sysctl("hw.model")
	if err != nil {
		return "", ""
	}
	build, err := unix.Sysctl("kern.osversion")
	if err != nil {
		return "", ""
	}
	return machine, build
}
