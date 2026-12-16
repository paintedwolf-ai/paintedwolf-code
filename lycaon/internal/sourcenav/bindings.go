package sourcenav

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/guidance"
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

// A complete name selection can miss every alias. Advertise a pending
// binding pass on the same pointer, only when the host can actually follow it.
func (l *ReachListInput) selectWarm(ctx context.Context, captures *navcapture.CaptureIndex, req navcapture.ReachRequest) {
	if !req.BindCalls || !l.Result.Coverage.Complete || len(l.targets) == 0 {
		return
	}
	p := captures.PreparedCalls(ctx, req)
	if p == nil && captures.MayRecover(req) {
		cov := &l.Result.Coverage
		cov.State, cov.Complete, cov.PartialReason = "partial", false, "bindings_pending"
		return
	}
	l.bindCalls(ctx, p)
}

func (l *ReachListInput) bindCalls(ctx context.Context, p *navcapture.PreparedCalls) {
	l.bindings = nil
	l.prepared = p
	remaining := graph.MaxCallSites
	seen := make(map[graph.CallTarget]bool, len(l.targets))
	for _, target := range l.targets {
		if seen[target] {
			continue
		}
		seen[target] = true
		if ctx.Err() != nil {
			return
		}
		if remaining <= 0 {
			l.bindings = append(l.bindings, targetEvidence{target, graph.CallResult{Truncated: true, Reason: "site_limit"}})
			continue
		}
		r := p.LookupCalls(ctx, target, remaining)
		remaining -= len(r.Resolved) + len(r.Candidates)
		l.bindings = append(l.bindings, targetEvidence{target, r})
	}
}

func (l *ReachListInput) mayDeliver(ctx context.Context, m navcapture.CaptureManifest) bool {
	if m.Authorize != nil && !m.Authorize(ctx) {
		return false
	}
	return len(l.bindings) == 0 || l.prepared.ValidateCalls(ctx)
}

// The syntactic section above these rows remains a separate, monotonic set.
// Its count never describes graph edges. Exclude calls in the changed file
// from display without excluding its declarations from graph resolution.
func writeCallEvidence(b *strings.Builder, in ReachListInput) {
	if in.Policy != PolicyWriteCalls && in.Policy != PolicyAreaContext {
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
				if in.externalSite(t, r, site) {
					fmt.Fprintf(b, "%s: %s:%d:%d bytes=%d-%d\n", kind, sanitizeDisplay(site.Path), site.Line, site.Column, site.StartByte, site.EndByte)
				}
			}
		}
		writeSites("resolved", r.Resolved)
		writeSites("candidate", r.Candidates)
	}
}

func (l *ReachListInput) externalSite(t graph.CallTarget, r graph.CallResult, s graph.CallSite) bool {
	if s.Path == t.Path || s.TargetID == "" || s.TargetID != r.TargetID {
		return false
	}
	return l.Policy != PolicyAreaContext || (l.AreaDir != "" && l.AreaDir != "." && !strings.HasPrefix(s.Path, l.AreaDir+"/"))
}

func (l *ReachListInput) hasSites() bool {
	for _, item := range l.bindings {
		for _, sites := range [][]graph.CallSite{item.result.Resolved, item.result.Candidates} {
			for _, site := range sites {
				if l.externalSite(item.target, item.result, site) {
					return true
				}
			}
		}
	}
	return false
}

func (c *areaCandidate) addTargets(ar guidance.SourceNavAreaRead, src []byte, parsed *guidance.SourceNavParsedUnits) {
	if len(src) == 0 || parsed == nil || parsed.RootID != ar.RootID || parsed.Path != ar.Path || parsed.ViewID != ar.ViewID || parsed.Revision != ar.Revision {
		return
	}
	var digest string
	for _, def := range parsed.Declarations {
		if len(c.targets) >= graph.MaxCallSites {
			return
		}
		norm := filekind.NormalizeIdentifier(c.language, def.Name)
		if _, ok := c.seenCallables[norm]; !ok || parsed.DeclarationCounts[norm] != 1 || def.FirstLine > ar.LastLine || def.LastLine < ar.FirstLine {
			continue
		}
		if digest == "" {
			digest = fmt.Sprintf("%x", sha256.Sum256(src))
		}
		c.targets = append(c.targets, graph.CallTarget{Path: ar.Path, Digest: digest, Name: def.Name, Language: c.language, StartByte: def.StartByte, EndByte: def.EndByte})
	}
}
