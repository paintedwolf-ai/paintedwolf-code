// Package hostzone names the host's time zone.
package hostzone

import (
	"path/filepath"
	"strings"
	"time"
)

const localtime = "/etc/localtime"

// Name returns the zone database name of the host's local time, or UTC when
// the host does not say which zone it uses.
func Name() string {
	// Go names the zone only when TZ sets it.
	if name := time.Local.String(); name != "" && name != "Local" {
		return name
	}
	return linkedZone(localtime)
}

// linkedZone names the zone file a localtime link points at.
func linkedZone(path string) string {
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "UTC"
	}
	_, name, ok := strings.Cut(filepath.ToSlash(target), "/zoneinfo/")
	if !ok {
		return "UTC"
	}
	if _, err := time.LoadLocation(name); err != nil {
		return "UTC"
	}
	return name
}
