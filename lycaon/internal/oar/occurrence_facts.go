package oar

// occurrenceFacts is the one set of published facts that selection, conditions,
// decisions and next steps of an occurrence read. Assembling a recovery fact
// adds that fact; the set is published again only when something may have
// changed another fact.
type occurrenceFacts struct {
	gc     *GuardContext
	decl   *EngineDeclaration
	anchor string
	// source is the state of gc's providers that pub reflects.
	source providerProgress
	pub    *FactPublisher
}

// providerProgress locates a point in an occurrence's lazy fact production.
type providerProgress struct {
	version      uint64
	observations int
}

// project returns the facts of gc under decl. The map is shared by every reader
// of the occurrence and later projections add to it, so a caller that binds
// names of its own works on a copy.
func (f *occurrenceFacts) project(gc *GuardContext, decl *EngineDeclaration) (map[string]any, error) {
	if gc == nil {
		return activationWithDeclaration(gc, decl)
	}
	added, now := gc.observationsSince(f.source.observations)
	current := f.pub != nil && f.gc == gc && f.decl == decl && f.anchor == gc.Anchor && f.source.version == now.version
	if current && len(added) > 0 {
		// Fixture inputs are resolved against the recovery facts before them.
		current = !gc.FromScenario
	}
	if !current {
		pub, _, err := publishOccurrence(gc, decl)
		if err != nil {
			f.pub = nil
			return nil, err
		}
		*f = occurrenceFacts{gc: gc, decl: decl, anchor: gc.Anchor, source: now, pub: pub}
	} else if len(added) > 0 {
		if err := publishLazyObservations(f.pub, added, decl); err != nil {
			f.pub = nil
			return nil, err
		}
		f.source = now
	}
	// The counts belong to the rule being evaluated, not to the occurrence.
	for name, count := range map[string]int64{"fire_count": gc.Counters.FireCount, "breaker_count": gc.Counters.BreakerCount} {
		if f.pub.Present(name) {
			f.pub.values[name] = count
		}
	}
	return f.pub.values, nil
}
