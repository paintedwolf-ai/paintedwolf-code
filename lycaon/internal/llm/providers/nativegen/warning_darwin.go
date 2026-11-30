//go:build darwin && arm64

package nativegen

import "golang.org/x/sys/unix"

func hostMemoryEnvelopes(config RuntimeConfig) []memoryEnvelope {
	if config.Backend != "mlx" {
		return nil
	}
	machine, err := unix.Sysctl("hw.model")
	if err != nil {
		return nil
	}
	build, err := unix.Sysctl("kern.osversion")
	if err != nil {
		return nil
	}
	return measuredHostEnvelopes(machine, build, config.PhysicalBytes)
}
