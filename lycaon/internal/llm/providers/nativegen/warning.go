package nativegen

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
