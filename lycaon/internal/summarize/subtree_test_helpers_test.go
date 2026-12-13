package summarize

import "strings"

// SumMaterialBottomUp aggregates directory material for test fixtures.
func SumMaterialBottomUp(node *SubtreeNode) {
	if node == nil || node.Kind == SubtreeKindFile || len(node.Children) == 0 || node.LoadChildren != nil {
		return
	}
	var sum Material
	for _, c := range node.Children {
		if c == nil {
			continue
		}
		SumMaterialBottomUp(c)
		node.UnknownMaterial = node.UnknownMaterial || c.UnknownMaterial
		sum.Defs += c.Material.Defs
		sum.SourceFiles += c.Material.SourceFiles
		sum.Bytes += c.Material.Bytes
	}
	node.Material = sum
}

// StructuralChild is a test fixture row for building SubtreeNode inputs.
type StructuralChild struct {
	Path        string
	Kind        string // file | dir
	SourceFiles int
	Bytes       int64
	Defs        int
	ZoomIn      bool
	Children    []StructuralChild
}

// BuildSubtree constructs a SubtreeNode fixture with aggregated material.
func BuildSubtree(root StructuralChild, _ int) *SubtreeNode {
	n := structuralToNode(root)
	SumMaterialBottomUp(n)
	return n
}

func structuralToNode(s StructuralChild) *SubtreeNode {
	kind := s.Kind
	if kind == "" {
		if len(s.Children) > 0 {
			kind = SubtreeKindDir
		} else {
			kind = SubtreeKindFile
		}
	}
	n := &SubtreeNode{
		Path:       strings.TrimPrefix(s.Path, "./"),
		Kind:       kind,
		RollupOnly: s.ZoomIn,
		Material: Material{
			Defs:        s.Defs,
			SourceFiles: s.SourceFiles,
			Bytes:       s.Bytes,
		},
	}
	if n.Kind == SubtreeKindFile && n.Material.SourceFiles == 0 && !s.ZoomIn {
		n.Material.SourceFiles = 1
	}
	for _, c := range s.Children {
		n.Children = append(n.Children, structuralToNode(c))
	}
	return n
}
