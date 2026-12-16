package summarize

// material prefers parsed definitions over file count.
func material(n *SubtreeNode) int {
	if n == nil {
		return 0
	}
	if n.Material.Defs > 0 {
		return n.Material.Defs
	}
	return n.Material.SourceFiles
}

// CloneSubtree deep-copies a tree.
func CloneSubtree(n *SubtreeNode) *SubtreeNode {
	if n == nil {
		return nil
	}
	var children []*SubtreeNode
	for _, c := range n.Children {
		children = append(children, CloneSubtree(c))
	}
	return &SubtreeNode{
		CatalogRootID:   n.CatalogRootID,
		UnknownMaterial: n.UnknownMaterial,
		Representative:  n.Representative,
		ChildCount:      n.ChildCount,
		Remainder:       n.Remainder,
		LoadChildren:    n.LoadChildren,
		Path:            n.Path,
		Kind:            n.Kind,
		Children:        children,
		RollupOnly:      n.RollupOnly,
		ScopePaths:      append([]string(nil), n.ScopePaths...),
		Cursor:          n.Cursor,
		CursorScope:     n.CursorScope,
		Revision:        n.Revision,
		Material:        n.Material,
		Rollup:          n.Rollup,
		RollupChildren:  n.RollupChildren,
	}
}
