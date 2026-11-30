//go:build darwin && arm64

package nativegen

import (
	"slices"

	"golang.org/x/sys/unix"
)

// This 32,730-token prefill reached EOS at normal pressure with an 8,231,393,280-byte
// peak process footprint. It admits optional context reuse only.
var measuredNormalEnvelopes = []memoryEnvelope{{
	Machine: "Mac14,12", OSBuild: "26B123", PhysicalBytes: 16 << 30,
	Artifact:   "080e17f977edb9396c50df9462e2519000dd324be0ae55b4d026f51c791d86e3",
	MaxContext: 32768, PrefillChunk: 128,
}}

// Warning admission requires a separately measured peak and emergency margin.
var measuredWarningEnvelopes = []memoryEnvelope{}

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
	var matches []memoryEnvelope
	for _, e := range slices.Concat(measuredNormalEnvelopes, measuredWarningEnvelopes) {
		if e.Machine == machine && e.OSBuild == build && e.PhysicalBytes == config.PhysicalBytes {
			matches = append(matches, e)
		}
	}
	return matches
}
