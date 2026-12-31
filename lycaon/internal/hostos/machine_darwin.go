//go:build darwin

package hostos

import "golang.org/x/sys/unix"

func platformVersion() (string, error) { return unix.Sysctl("kern.osproductversion") }

func platformPhysicalMemory() (uint64, error) { return unix.SysctlUint64("hw.memsize") }
