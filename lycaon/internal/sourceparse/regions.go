package sourceparse

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/odvcencio/gotreesitter/grammars"
)

// Vue embeds source only at CST-delimited script and directive leaves. Keep
// the original nodes and insert parsed children with parent/file coordinates.
func (p *Parser) regions(ctx context.Context, src []byte, outer graph.Syntax, children *childSyntax) (graph.Syntax, error) {
	type region struct{ language, field string }
	held := cap(outer.Nodes) + cap(outer.Comments) + cap(outer.Declarations)
	if children != nil {
		held += children.cost
	}
	if err := graph.AdmitSyntax(ctx, held+len(outer.Nodes)); err != nil {
		return graph.Syntax{}, err
	}
	leaves := map[int]region{}
	scoped := make([]bool, len(outer.Nodes))
	scripts := map[int]repomap.EmbedAttributes{}

	raw := func(i int) string { n := outer.Nodes[i]; return string(src[n.Start:n.End]) }
	for i, n := range outer.Nodes {
		if n.Parent < 0 || outer.Nodes[n.Parent].Kind != "start_tag" {
			continue
		}
		element := outer.Nodes[n.Parent].Parent
		if element < 0 {
			continue
		}
		if (n.Kind == "attribute" || n.Kind == "directive_attribute") && outer.Nodes[element].Kind == "script_element" {
			attrs := scripts[element]
			attrs.Add(raw(i))
			scripts[element] = attrs
		}
		if n.Kind == "directive_attribute" {
			directive := raw(i)
			if strings.HasPrefix(directive, "v-slot") || strings.HasPrefix(directive, "v-for") || strings.HasPrefix(directive, "#") {
				scoped[element] = true
			}
		}
	}
	for i, n := range outer.Nodes {
		if n.Parent < 0 {
			continue
		}
		switch n.Kind {
		case "raw_text":
			attrs := scripts[n.Parent]
			if !attrs.Setup() || !repomap.HasEmbeddedSource(src[n.Start:n.End]) {
				continue
			}
			language := attrs.ScriptLanguage()
			if language == "" {
				return graph.Syntax{}, graph.ErrSyntax
			}
			leaves[i] = region{language, "script_setup"}
		case "attribute_value":
			value := n.Parent
			if outer.Nodes[value].Kind == "quoted_attribute_value" {
				value = outer.Nodes[value].Parent
			}
			if value < 0 || outer.Nodes[value].Kind != "directive_attribute" {
				continue
			}
			text := raw(value)
			if !strings.HasPrefix(text, "@") && !strings.HasPrefix(text, "v-on:") {
				continue
			}
			field := "event_handler"
			for at := value; at > 0; at = outer.Nodes[at].Parent {
				if scoped[at] {
					field = "scoped_event"
					break
				}
			}
			leaves[i] = region{"javascript", field}
		}
	}
	if len(leaves) == 0 {
		return outer, nil
	}
	if len(leaves) > 256 {
		return graph.Syntax{}, graph.ErrLimit
	}
	parsedLeaves := make(map[int]graph.Syntax, len(leaves))
	nodes, decls := len(outer.Nodes), len(outer.Declarations)
	for i, n := range outer.Nodes {
		region, ok := leaves[i]
		if !ok {
			continue
		}
		grammar := grammars.DetectLanguageByName(region.language)
		if grammar == nil {
			return graph.Syntax{}, graph.ErrSyntax
		}
		parsed, ok := children.take(n.Start, n.End, grammar.Name)
		if !ok {
			if children != nil && region.field == "script_setup" {
				return graph.Syntax{}, graph.ErrSyntax
			}
			var err error
			parsed, err = p.project(ctx, *grammar, src[n.Start:n.End], held+len(outer.Nodes))
			if err != nil {
				return graph.Syntax{}, err
			}
			held += cap(parsed.Nodes) + cap(parsed.Comments) + cap(parsed.Declarations)
		}
		parsedLeaves[i] = parsed
		nodes += len(parsed.Nodes)
		decls += len(parsed.Declarations)
	}
	if err := graph.AdmitSyntax(ctx, held+len(outer.Nodes)+nodes+decls); err != nil {
		return graph.Syntax{}, err
	}
	out := graph.Syntax{Malformed: outer.Malformed, Nodes: make([]graph.Node, 0, nodes), Declarations: make([]graph.Declaration, len(outer.Declarations), decls)}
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
		region := leaves[i]
		out.Malformed = out.Malformed || parsed.Malformed
		base := len(out.Nodes)
		for _, child := range parsed.Nodes {
			if child.Parent < 0 {
				child.Parent = positions[i]
				child.Field = region.field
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
		for _, decl := range parsed.Declarations {
			decl.Start += n.Start
			decl.End += n.Start
			out.Declarations = append(out.Declarations, decl)
		}
	}
	return out, nil
}
