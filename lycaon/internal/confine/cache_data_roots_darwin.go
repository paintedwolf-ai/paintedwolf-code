//go:build darwin && !ios

package confine

const (
	writableState   = true
	userCacheSubdir = "Library/Caches"
)
