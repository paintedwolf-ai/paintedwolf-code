package confine

// realization is how a platform's boundary sees paths and the environment a
// confined process needs; each platform declares it in its own file.
type realization struct {
	// pathAliases are directory links the boundary matches before resolving
	// them; a root below a target is also registered under its link.
	pathAliases []pathAlias
	// xcrunCache is true where developer tool shims keep an xcrun lookup
	// cache that must move into a writable root.
	xcrunCache bool
}

// pathAlias is a directory link and its canonical target.
type pathAlias struct {
	Link, Target string
}
