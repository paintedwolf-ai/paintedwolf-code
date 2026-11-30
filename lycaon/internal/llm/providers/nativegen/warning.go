package nativegen

// A warningEnvelope belongs to one tested MLX binary/model configuration.
// Peak includes the incremental host and device footprint of a cold turn.
type warningEnvelope struct {
	Machine, OSBuild, Artifact string
	PhysicalBytes              uint64
	MaxContext, PrefillChunk   int
	PeakBytes, MarginBytes     uint64
}

// Add measured cohorts here with their hardware evidence. A missing match
// keeps a new allocation deferred during a memory warning.
var measuredWarningEnvelopes = []warningEnvelope{}

func (p *Runtime) warningFor(artifact string, required int) *warningEnvelope {
	for i := range p.warningEnvelopes {
		e := &p.warningEnvelopes[i]
		if e.Artifact == artifact && e.PrefillChunk == p.config.PrefillChunk && required <= e.MaxContext && e.PeakBytes > 0 && e.MarginBytes > 0 {
			return e
		}
	}
	return nil
}

func (p *Runtime) warningForArtifact(child *rpcProcess, window int) *warningEnvelope {
	if child.lease == nil {
		return nil
	}
	id, err := runtimeArtifactID(child.lease.Manifest)
	if err != nil {
		return nil
	}
	return p.warningFor(id, window)
}
