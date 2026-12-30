package sourceparse

import (
	"context"
	"slices"

	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/odvcencio/gotreesitter/grammars"
)

// Reasons for a region without facts.
const (
	regionLanguage = "unsupported_embedded_language"
	// regionLimit marks the first region past the limit. Later ones have no
	// facts either.
	regionLimit = "embedded_region_limit"
)

// regionField names how a region binds its names.
func regionField(r repomap.EmbeddedRegion) string {
	switch {
	case r.Handler && r.Scoped:
		return "scoped_event"
	case r.Handler:
		return "event_handler"
	case r.Setup:
		return "script_setup"
	default:
		return "script"
	}
}

// regions parses the scripts and event handlers of a Vue file. The original
// nodes stay, and parsed children are inserted with parent and file
// coordinates. A syntax error in a region is one of the file. A region without
// a parser is a gap and keeps its siblings.
func (p *Parser) regions(ctx context.Context, src []byte, outer graph.Syntax, listed []repomap.EmbeddedRegion, held *repomap.Document) (graph.Syntax, error) {
	size := cap(outer.Nodes) + cap(outer.Comments) + cap(outer.Declarations)
	if err := graph.AdmitSyntax(ctx, size+len(outer.Nodes)); err != nil {
		return graph.Syntax{}, err
	}
	bySpan := map[[2]int]repomap.EmbeddedRegion{}
	for _, r := range listed {
		bySpan[[2]int{r.Start, r.End}] = r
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
	var gaps []graph.SyntaxGap
	parses := 0
	parsedLeaves := make(map[int]graph.Syntax, len(leaves))
	nodes, decls := len(outer.Nodes), len(outer.Declarations)
	for i, n := range outer.Nodes {
		region, ok := leaves[i]
		if !ok {
			continue
		}
		if region.Language != "" {
			if parses == repomap.MaxEmbeddedRegions {
				gaps = append(gaps, graph.SyntaxGap{Reason: regionLimit, Line: n.Line, Column: n.Column})
				break
			}
			parses++
		}
		parsed, reason, err := p.region(ctx, src[n.Start:n.End], region, size+len(outer.Nodes), script(held, region))
		if err != nil {
			return graph.Syntax{}, err
		}
		if reason != "" {
			gaps = append(gaps, graph.SyntaxGap{Reason: reason, Line: n.Line, Column: n.Column})
			continue
		}
		size += cap(parsed.Nodes) + cap(parsed.Comments) + cap(parsed.Declarations)
		parsedLeaves[i] = parsed
		nodes += len(parsed.Nodes)
		decls += len(parsed.Declarations)
	}
	if err := graph.AdmitSyntax(ctx, size+len(outer.Nodes)+nodes+decls); err != nil {
		return graph.Syntax{}, err
	}
	out := graph.Syntax{Malformed: outer.Malformed, Unread: slices.Clone(outer.Unread), Gaps: gaps, Nodes: make([]graph.Node, 0, nodes), Declarations: make([]graph.Declaration, len(outer.Declarations), decls)}
	copy(out.Declarations, outer.Declarations)
	positions := make([]int, len(outer.Nodes))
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
		out.Malformed = out.Malformed || parsed.Malformed
		for _, span := range parsed.Unread {
			out.Unread = append(out.Unread, [2]int{span[0] + n.Start, span[1] + n.Start})
		}
		for _, decl := range parsed.Declarations {
			decl.Start += n.Start
			decl.End += n.Start
			out.Declarations = append(out.Declarations, decl)
		}
	}
	return out, nil
}

// script is the parse of a region that comes with the file's, or nil.
func script(held *repomap.Document, region repomap.EmbeddedRegion) *repomap.Document {
	if held == nil {
		return nil
	}
	for _, script := range held.Scripts {
		if script.Region.Start == region.Start {
			return script.Document
		}
	}
	return nil
}

// region parses one region, or says why it has no facts.
func (p *Parser) region(ctx context.Context, src []byte, r repomap.EmbeddedRegion, size int, held *repomap.Document) (graph.Syntax, string, error) {
	if r.Language == "" {
		return graph.Syntax{}, regionLanguage, nil
	}
	grammar := grammars.DetectLanguageByName(r.Language)
	if grammar == nil {
		return graph.Syntax{}, regionLanguage, nil
	}
	parsed, err := p.project(ctx, *grammar, src, size, held, nil)
	if err != nil {
		return graph.Syntax{}, "", err
	}
	return parsed, "", nil
}
