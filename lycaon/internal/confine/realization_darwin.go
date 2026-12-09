package confine

// platformRealization: Seatbelt matches a path before resolving its links,
// and /var and /tmp link into /private; Apple's developer tool shims keep an
// xcrun lookup cache.
var platformRealization = realization{
	pathAliases: []pathAlias{{Link: "/var", Target: "/private/var"}, {Link: "/tmp", Target: "/private/tmp"}},
	xcrunCache:  true,
}
