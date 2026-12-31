package jq

import (
	"math/big"
	"strings"

	"github.com/lycaon/lycaon/internal/tools/native/docedit"
	"github.com/mikefarah/yq/v4/pkg/yqlib"
)

// CandidateValue turns a yq node into the value the editor compares. Numbers
// keep their literal; tags the kind implies are left out.
func CandidateValue(n *yqlib.CandidateNode) (*docedit.Value, error) {
	return candidateValue(n, 0, true)
}

// ResultValue is a yq result as this document's format can state it. yq reads
// an integer with leading zeros as decimal when it leaves YAML.
func (d *Document) ResultValue(n *yqlib.CandidateNode) (*docedit.Value, error) {
	v, err := CandidateValue(n)
	if err == nil && d.format != "yaml" {
		dropLeadingZeros(v)
	}
	return v, err
}

func dropLeadingZeros(v *docedit.Value) {
	if n, ok := new(big.Int).SetString(v.Text, 10); ok && v.Kind == docedit.Number {
		v.Text = n.String()
	}
	for _, item := range v.Items {
		dropLeadingZeros(item)
	}
	for _, m := range v.Members {
		dropLeadingZeros(m.Value)
	}
}

// candidateValue refuses a repeated key when once is set. A program that only
// reads takes the last one.
func candidateValue(n *yqlib.CandidateNode, depth int, once bool) (*docedit.Value, error) {
	if depth > docedit.MaxDepth {
		return nil, docedit.ErrDepth
	}
	v := &docedit.Value{Meta: candidateMeta(n), Origin: origin(n)}
	switch n.Kind {
	case yqlib.MappingNode:
		v.Kind = docedit.Mapping
		seen := map[string]bool{}
		for i := 0; i+1 < len(n.Content); i += 2 {
			k := n.Content[i]
			if k.Kind != yqlib.ScalarNode && k.Kind != yqlib.AliasNode {
				return nil, &docedit.Unsayable{Kind: "complex_key", Line: k.Line}
			}
			if once && seen[k.Value] && k.Tag != "!!merge" {
				return nil, &docedit.Unsayable{Kind: "duplicate_key", Line: k.Line}
			}
			seen[k.Value] = true
			child, err := candidateValue(n.Content[i+1], depth+1, once)
			if err != nil {
				return nil, err
			}
			v.Members = append(v.Members, docedit.Member{Key: k.Value, KeyKind: keyKind(k), KeyMeta: candidateMeta(k), Value: child})
		}
	case yqlib.SequenceNode:
		v.Kind = docedit.Sequence
		for _, c := range n.Content {
			child, err := candidateValue(c, depth+1, once)
			if err != nil {
				return nil, err
			}
			v.Items = append(v.Items, child)
		}
	case yqlib.AliasNode:
		v.Kind, v.Text = docedit.Alias, n.Value
	default:
		v.Kind, v.Text = scalarKind(n), n.Value
	}
	return v, nil
}

func scalarKind(n *yqlib.CandidateNode) docedit.Kind {
	switch n.Tag {
	case "!!null":
		return docedit.Null
	case "!!bool":
		return docedit.Bool
	case "!!int", "!!float":
		return docedit.Number
	case "!!timestamp":
		return docedit.Time
	}
	return docedit.String
}

func keyKind(n *yqlib.CandidateNode) docedit.Kind {
	switch {
	case n.Kind == yqlib.AliasNode:
		return docedit.Alias
	case n.Tag == "!!merge":
		return docedit.Bool
	}
	return scalarKind(n)
}

func candidateMeta(n *yqlib.CandidateNode) docedit.Meta {
	m := docedit.Meta{
		Anchor: n.Anchor,
		Head:   docedit.NormalComment(joinComments(leadingComments(n.LeadingContent), n.HeadComment)),
		Line:   docedit.NormalComment(n.LineComment),
		Foot:   docedit.NormalComment(n.FootComment),
	}
	if n.Kind == yqlib.AliasNode {
		m.Anchor = ""
		return m
	}
	if n.Tag != "" && (n.Style&yqlib.TaggedStyle != 0 || !strings.HasPrefix(n.Tag, "!!")) {
		m.Tag = n.Tag
	}
	switch {
	case n.Style&yqlib.DoubleQuotedStyle != 0:
		m.Style = docedit.DoubleQuoted
	case n.Style&yqlib.SingleQuotedStyle != 0:
		m.Style = docedit.SingleQuoted
	case n.Style&yqlib.LiteralStyle != 0:
		m.Style = docedit.Literal
	case n.Style&yqlib.FoldedStyle != 0:
		m.Style = docedit.Folded
	case n.Style&yqlib.FlowStyle != 0:
		m.Style = docedit.Flow
	}
	return m
}

func joinComments(a, b string) string {
	if a == "" || b == "" {
		return a + b
	}
	return a + "\n" + b
}

// leadingComments drops the separators and directives yq keeps with the
// comments above a document.
func leadingComments(content string) string {
	var lines []string
	for line := range strings.Lines(content) {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, "#") {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

// yq copies a node's own file index with the node and reads only the root's.
// Nodes below the root therefore carry the identity of their source value,
// which tells apart equal elements after a program moved or removed some.
func origin(n *yqlib.CandidateNode) int {
	if n.Parent == nil {
		return 0
	}
	parent := n.Parent
	n.Parent = nil
	id := n.GetFileIndex()
	n.Parent = parent
	return id
}

func markOrigins(root *yqlib.CandidateNode) {
	next := 0
	var mark func(*yqlib.CandidateNode)
	mark = func(n *yqlib.CandidateNode) {
		for i, c := range n.Content {
			if n.Kind == yqlib.MappingNode && i%2 == 0 {
				continue
			}
			next++
			c.SetFileIndex(next)
			mark(c)
		}
	}
	mark(root)
}

// candidate builds the yq node of a JSON or TOML value.
func candidate(v *docedit.Value) *yqlib.CandidateNode {
	n := &yqlib.CandidateNode{Kind: yqlib.ScalarNode, Value: v.Text, HeadComment: v.Meta.Head, LineComment: v.Meta.Line}
	switch v.Kind {
	case docedit.Null:
		n.Tag = "!!null"
	case docedit.Bool:
		n.Tag = "!!bool"
	case docedit.Number:
		n.Tag = "!!int"
		if lower := strings.ToLower(v.Text); strings.Contains(lower, ".") || strings.HasSuffix(lower, "inf") || strings.HasSuffix(lower, "nan") ||
			strings.Contains(lower, "e") && !strings.HasPrefix(strings.TrimLeft(lower, "+-"), "0x") {
			n.Tag = "!!float"
		}
	case docedit.Time:
		n.Tag = "!!timestamp"
	case docedit.Sequence:
		n.Kind, n.Tag = yqlib.SequenceNode, "!!seq"
		for _, item := range v.Items {
			n.AddChild(candidate(item))
		}
	case docedit.Mapping:
		n.Kind, n.Tag = yqlib.MappingNode, "!!map"
		for _, m := range v.Members {
			n.AddKeyValueChild(&yqlib.CandidateNode{Kind: yqlib.ScalarNode, Tag: "!!str", Value: m.Key, IsMapKey: true}, candidate(m.Value))
		}
	default:
		n.Tag = "!!str"
	}
	return n
}
