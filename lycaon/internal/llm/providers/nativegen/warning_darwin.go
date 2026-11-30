//go:build darwin && arm64

package nativegen

import "golang.org/x/sys/unix"

func hostWarningEnvelopes(config RuntimeConfig) []warningEnvelope {
	if config.Backend != "mlx" || len(measuredWarningEnvelopes) == 0 {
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
	var matches []warningEnvelope
	for _, e := range measuredWarningEnvelopes {
		if e.Machine == machine && e.OSBuild == build && e.PhysicalBytes == config.PhysicalBytes {
			matches = append(matches, e)
		}
	}
	return matches
}
