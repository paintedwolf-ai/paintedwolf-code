package howlparse

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/howl/graph"
)

// Vue embeds source only at CST-delimited script and directive leaves. Keep
// the original nodes and insert parsed children with parent/file coordinates.
func (p *Parser) regions(ctx context.Context, src []byte, outer graph.Syntax) (graph.Syntax, error) {
	type region struct{ path, field string }
	leaves := map[int]region{}
	scoped := make([]bool, len(outer.Nodes))
	setup := map[int]bool{}
	languages := map[int]string{}
	raw := func(i int) string { n := outer.Nodes[i]; return string(src[n.Start:n.End]) }
	for i, n := range outer.Nodes {
		if n.Parent < 0 || outer.Nodes[n.Parent].Kind != "start_tag" {
			continue
		}
		element := outer.Nodes[n.Parent].Parent
		if element < 0 {
			continue
		}
		switch n.Kind {
		case "attribute":
			if outer.Nodes[element].Kind != "script_element" {
				continue
			}
			key, value, _ := strings.Cut(raw(i), "=")
			switch strings.TrimSpace(key) {
			case "setup":
				setup[element] = true
			case "lang":
				languages[element] = strings.Trim(strings.TrimSpace(value), "'\"")
			}
		case "directive_attribute":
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
			if !setup[n.Parent] {
				continue
			}
			switch languages[n.Parent] {
			case "", "js":
				leaves[i] = region{"region.js", "script_setup"}
			case "ts":
				leaves[i] = region{"region.ts", "script_setup"}
			}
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
			leaves[i] = region{"region.js", field}
		}
	}
	if len(leaves) == 0 {
		return outer, nil
	}
	if len(leaves) > 256 {
		return graph.Syntax{}, graph.ErrLimit
	}
	out := graph.Syntax{Malformed: outer.Malformed, Declarations: append([]graph.Declaration(nil), outer.Declarations...)}
	positions := make([]int, len(outer.Nodes))
	for i, n := range outer.Nodes {
		if n.Parent >= 0 {
			n.Parent = positions[n.Parent]
		}
		positions[i] = len(out.Nodes)
		out.Nodes = append(out.Nodes, n)
		region, ok := leaves[i]
		if !ok {
			continue
		}
		grammar := filekind.GrammarForPath(region.path)
		if grammar == nil {
			return graph.Syntax{}, graph.ErrSyntax
		}
		parsed, err := p.shared(ctx, *grammar, src[n.Start:n.End])
		if err != nil {
			return graph.Syntax{}, err
		}
		if err := graph.AdmitSyntax(ctx, len(out.Nodes)+len(outer.Nodes)-i-1+len(parsed.syntax.Nodes)); err != nil {
			return graph.Syntax{}, err
		}
		out.Malformed = out.Malformed || parsed.syntax.Malformed
		base := len(out.Nodes)
		for _, child := range parsed.syntax.Nodes {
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
		for _, decl := range parsed.syntax.Declarations {
			decl.Start += n.Start
			decl.End += n.Start
			out.Declarations = append(out.Declarations, decl)
		}
	}
	return out, nil
}
