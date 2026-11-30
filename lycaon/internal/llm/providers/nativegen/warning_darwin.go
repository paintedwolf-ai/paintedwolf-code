//go:build darwin && arm64

package nativegen

import (
	"slices"

	"golang.org/x/sys/unix"
)

const stock12BManifest = "080e17f977edb9396c50df9462e2519000dd324be0ae55b4d026f51c791d86e3"

// Both filled-window trials reached EOS at normal pressure. These rows permit
// optional reuse only while the current inspection, reservation and growth fit.
var measuredNormalEnvelopes = []memoryEnvelope{
	{Machine: "Mac14,12", OSBuild: "26B123", PhysicalBytes: 16 << 30,
		Artifact: stock12BManifest, MaxContext: 32768, PrefillChunk: 128},
	{Machine: "MacBookPro18,3", OSBuild: "24G720", PhysicalBytes: 32 << 30,
		Artifact: stock12BManifest, MaxContext: 65536, PrefillChunk: 128},
}

// The resident runner advanced through two sustained Darwin warnings at 28,672
// context. Preserve the tested whole-process budget plus a separate OS margin.
var measuredWarningEnvelopes = []memoryEnvelope{
	{Machine: "Mac14,12", OSBuild: "26B123", PhysicalBytes: 16 << 30,
		Artifact: stock12BManifest, MaxContext: 28672, PrefillChunk: 128,
		PeakBytes: 9_075_179_520, MarginBytes: 1 << 30},
}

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

func measuredHostEnvelopes(machine, build string, physicalBytes uint64) []memoryEnvelope {
	var matches []memoryEnvelope
	for _, e := range slices.Concat(measuredNormalEnvelopes, measuredWarningEnvelopes) {
		if e.Machine == machine && e.OSBuild == build && e.PhysicalBytes == physicalBytes {
			matches = append(matches, e)
		}
	}
	return matches
}
