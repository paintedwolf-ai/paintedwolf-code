//go:build !darwin

package confine

// platformRealization: the boundary resolves links before matching, and no
// developer tool shim keeps a lookup cache.
var platformRealization = realization{}
