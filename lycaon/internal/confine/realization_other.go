//go:build !darwin

package confine

func platformUserTemp() string  { return "" }
func platformUserCache() string { return "" }

// platformRealization: the boundary resolves links before matching, and no
// developer tool shim keeps a lookup cache.
var platformRealization = realization{}
