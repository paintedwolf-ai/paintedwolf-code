package sourceparse

import (
	"context"

	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/odvcencio/gotreesitter/grammars"
)

// regionField names how a region binds its names.
func regionField(r repomap.EmbeddedRegion) string {
	switch {
	case r.Element == repomap.EmbedHandler && r.Scoped:
		return "scoped_event"
	case r.Element == repomap.EmbedHandler:
		return "event_handler"
	case r.Setup:
		return "script_setup"
	default:
		return "script"
	}
}

// regions parses the scripts and event handlers of a Vue file. The original
// nodes stay, and parsed children are inserted with parent and file
// coordinates. A region that cannot be read is a gap and keeps its siblings.
func (p *Parser) regions(ctx context.Context, src []byte, outer graph.Syntax, listed []repomap.EmbeddedRegion) (graph.Syntax, error) {
	held := cap(outer.Nodes) + cap(outer.Comments) + cap(outer.Declarations)
	if err := graph.AdmitSyntax(ctx, held+len(outer.Nodes)); err != nil {
		return graph.Syntax{}, err
	}
	bySpan := map[[2]int]repomap.EmbeddedRegion{}
	for _, r := range listed {
		if r.Element != repomap.EmbedStyle {
			bySpan[[2]int{r.Start, r.End}] = r
		}
	}
	leaves := map[int]repomap.EmbeddedRegion{}
	for i, n := range outer.Nodes {
		if n.Kind != "raw_text" && n.Kind != "attribute_value" {
			continue
		}
		if r, ok := bySpan[[2]int{n.Start, n.End}]; ok {
			leaves[i] = r
		}
	}
	if len(leaves) == 0 {
		return outer, nil
	}
	if len(leaves) > repomap.MaxEmbeddedRegions {
		return graph.Syntax{}, graph.ErrLimit
	}
	var gaps []graph.SyntaxGap
	parsedLeaves := make(map[int]graph.Syntax, len(leaves))
	nodes, decls := len(outer.Nodes), len(outer.Declarations)
	for i, n := range outer.Nodes {
		region, ok := leaves[i]
		if !ok {
			continue
		}
		parsed, reason, err := p.region(ctx, src[n.Start:n.End], region, held+len(outer.Nodes))
		if err != nil {
			return graph.Syntax{}, err
		}
		if reason != "" {
			gaps = append(gaps, graph.SyntaxGap{Reason: string(reason), Line: n.Line, Column: n.Column})
			continue
		}
		held += cap(parsed.Nodes) + cap(parsed.Comments) + cap(parsed.Declarations)
		parsedLeaves[i] = parsed
		nodes += len(parsed.Nodes)
		decls += len(parsed.Declarations)
	}
	if err := graph.AdmitSyntax(ctx, held+len(outer.Nodes)+nodes+decls); err != nil {
		return graph.Syntax{}, err
	}
	out := graph.Syntax{Malformed: outer.Malformed, Unread: outer.Unread, Gaps: gaps, Nodes: make([]graph.Node, 0, nodes), Declarations: make([]graph.Declaration, len(outer.Declarations), decls)}
	copy(out.Declarations, outer.Declarations)
	positions := make([]int, len(outer.Nodes))
	var added []graph.AddedToken
	for i, n := range outer.Nodes {
		if n.Parent >= 0 {
			n.Parent = positions[n.Parent]
		}
		positions[i] = len(out.Nodes)
		out.Nodes = append(out.Nodes, n)
		parsed, ok := parsedLeaves[i]
		if !ok {
			continue
		}
		field := regionField(leaves[i])
		base := len(out.Nodes)
		for _, child := range parsed.Nodes {
			if child.Parent < 0 {
				child.Parent = positions[i]
				child.Field = field
			} else {
				child.Parent += base
			}
			child.Start += n.Start
			child.End += n.Start
			if child.Line == 1 {
				child.Column += n.Column - 1
			}
			child.Line += n.Line - 1
			out.Nodes = append(out.Nodes, child)
		}
		for _, token := range parsed.Added {
			added = append(added, graph.AddedToken{Parent: token.Parent + base, At: token.At + n.Start})
		}
		for _, decl := range parsed.Declarations {
			decl.Start += n.Start
			decl.End += n.Start
			out.Declarations = append(out.Declarations, decl)
		}
	}
	for _, token := range outer.Added {
		out.Added = append(out.Added, graph.AddedToken{Parent: positions[token.Parent], At: token.At})
	}
	out.Added = append(out.Added, added...)
	return out, nil
}

// region parses one region, or says why it has no facts.
func (p *Parser) region(ctx context.Context, src []byte, r repomap.EmbeddedRegion, held int) (graph.Syntax, repomap.EmbedGapReason, error) {
	if r.Language == "" {
		return graph.Syntax{}, repomap.EmbedUnsupported, nil
	}
	grammar := grammars.DetectLanguageByName(r.Language)
	if grammar == nil {
		return graph.Syntax{}, repomap.EmbedUnsupported, nil
	}
	parsed, err := p.project(ctx, *grammar, src, held, nil)
	if err != nil {
		return graph.Syntax{}, "", err
	}
	if parsed.Malformed {
		return graph.Syntax{}, repomap.EmbedMalformed, nil
	}
	return parsed, "", nil
}
