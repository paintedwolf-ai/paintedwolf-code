//go:build (!linux && !darwin) || android || ios

package confine

const (
	writableState   = true
	userCacheSubdir = ""
)
