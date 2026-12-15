package sourcenav

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
)

// Match the committed declaration's exact name and line inside its callable.
// Removed or indistinguishable declarations stay name-only. Never bind them
// to a declaration that happens to have the old name in the new revision.
func committedTargets(path, language string, src []byte, changes []repomap.CallableChange, defs []repomap.DefinitionSpan) []graph.CallTarget {
	if len(changes) > graph.MaxCallSites {
		return nil
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(src))
	var targets []graph.CallTarget
	for _, c := range changes {
		if c.After == nil {
			continue
		}
		var target graph.CallTarget
		for _, def := range defs {
			if def.Name != c.After.Name || def.NameLine != c.After.NameLine || def.StartByte < c.After.StartByte || def.EndByte > c.After.EndByte {
				continue
			}
			if target.Path != "" {
				target = graph.CallTarget{}
				break
			}
			target = graph.CallTarget{Path: path, Language: language, Digest: digest, Name: def.Name, StartByte: def.StartByte, EndByte: def.EndByte}
		}
		if target.Path != "" {
			targets = append(targets, target)
		}
	}
	return targets
}

type targetEvidence struct {
	target graph.CallTarget
	result graph.CallResult
}

func (d *reachDelivery) bindCalls(p *navcapture.ReachPreparation) {
	remaining := graph.MaxCallSites
	for _, target := range d.list.targets {
		if remaining <= 0 {
			d.list.bindings = append(d.list.bindings, targetEvidence{target, graph.CallResult{Truncated: true, Reason: "site_limit"}})
			continue
		}
		r := p.LookupCalls(d.ctx, target, remaining)
		remaining -= len(r.Resolved) + len(r.Candidates)
		d.list.bindings = append(d.list.bindings, targetEvidence{target, r})
	}
}

func (d *reachDelivery) mayDeliver(ctx context.Context, p *navcapture.ReachPreparation) bool {
	m := d.request.Manifest
	if m.Authorize != nil && !m.Authorize(ctx) {
		return false
	}
	return len(d.list.bindings) == 0 || p.ValidateCalls(ctx)
}

// The syntactic section above these rows remains a separate, monotonic set.
// Its count never describes graph edges. Exclude calls in the changed file
// from display without excluding its declarations from graph resolution.
func writeCallEvidence(b *strings.Builder, in ReachListInput) {
	if in.Policy != PolicyWriteCalls {
		return
	}
	if len(in.bindings) == 0 {
		b.WriteString("bindings: unavailable\n")
		return
	}
	for _, item := range in.bindings {
		t, r := item.target, item.result
		fmt.Fprintf(b, "binding: %s:%d-%d name=%s complete=%t ambiguous=%t truncated=%t reason=%s\n", sanitizeDisplay(t.Path), t.StartByte, t.EndByte, sanitizeDisplay(t.Name), r.Complete, r.Ambiguous, r.Truncated, sanitizeDisplay(r.Reason))
		writeSites := func(kind string, sites []graph.CallSite) {
			for _, site := range sites {
				if site.Path != t.Path && site.TargetID != "" && site.TargetID == r.TargetID {
					fmt.Fprintf(b, "%s: %s:%d:%d bytes=%d-%d\n", kind, sanitizeDisplay(site.Path), site.Line, site.Column, site.StartByte, site.EndByte)
				}
			}
		}
		writeSites("resolved", r.Resolved)
		writeSites("candidate", r.Candidates)
	}
}
