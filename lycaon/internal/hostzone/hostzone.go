// Package hostzone names the host's time zone.
package hostzone

import (
	"errors"
	"io/fs"
	"path/filepath"
	"strings"
	"time"
)

const localtime = "/etc/localtime"

// Name returns the zone database name of the host's local time, or nothing when
// the host does not say which zone it uses.
func Name() string {
	// Go names the zone only when TZ sets it.
	if name := time.Local.String(); name != "" && name != "Local" {
		return known(name)
	}
	return linkedZone(localtime)
}

// linkedZone names the zone file a localtime link points at. A host without one
// keeps UTC.
func linkedZone(path string) string {
	target, err := filepath.EvalSymlinks(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "UTC"
	}
	if err != nil {
		return ""
	}
	_, name, _ := strings.Cut(filepath.ToSlash(target), "/zoneinfo/")
	return known(name)
}

// known returns name if the zone database has it.
func known(name string) string {
	if name == "" {
		return ""
	}
	if _, err := time.LoadLocation(name); err != nil {
		return ""
	}
	return name
}
