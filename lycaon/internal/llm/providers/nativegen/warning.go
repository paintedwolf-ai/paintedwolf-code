package nativegen

import "slices"

// A memoryEnvelope records a tested MLX configuration. PeakBytes and MarginBytes
// are set only when a foreground turn was qualified during memory warning.
type memoryEnvelope struct {
	Machine, OSBuild, Artifact string
	PhysicalBytes              uint64
	MaxContext, PrefillChunk   int
	PeakBytes, MarginBytes     uint64
	ColdWarningQualified       bool
}

func (p *Runtime) envelopesFor(artifact string, required int) (reuse, warning *memoryEnvelope) {
	for i := range p.memoryEnvelopes {
		e := &p.memoryEnvelopes[i]
		if e.Artifact != artifact || e.PrefillChunk != p.config.PrefillChunk || required > e.MaxContext {
			continue
		}
		if reuse == nil || e.MaxContext < reuse.MaxContext {
			reuse = e
		}
		if e.PeakBytes > 0 && e.MarginBytes > 0 && (warning == nil || e.MaxContext < warning.MaxContext) {
			warning = e
		}
	}
	return reuse, warning
}

func (p *Runtime) warningFor(artifact string, required int) *memoryEnvelope {
	_, warning := p.envelopesFor(artifact, required)
	return warning
}

func (p *Runtime) warningForArtifact(child *rpcProcess, window int) *memoryEnvelope {
	if child.lease == nil {
		return nil
	}
	id, err := runtimeArtifactID(child.lease.Manifest)
	if err != nil {
		return nil
	}
	return p.warningFor(id, window)
}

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
	machine, build := hostMemoryIdentity()
	return measuredHostEnvelopes(machine, build, config.PhysicalBytes)
}

func measuredHostEnvelopes(machine, build string, physicalBytes uint64) []memoryEnvelope {
	if machine == "" || build == "" {
		return nil
	}
	var matches []memoryEnvelope
	for _, e := range slices.Concat(measuredNormalEnvelopes, measuredWarningEnvelopes) {
		if e.Machine == machine && e.OSBuild == build && e.PhysicalBytes == physicalBytes {
			matches = append(matches, e)
		}
	}
	return matches
}
