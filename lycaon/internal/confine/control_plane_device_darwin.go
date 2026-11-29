//go:build darwin

package confine

import "strings"

func isControlPlaneRawDisk(path string) bool {
	return strings.HasPrefix(path, "/dev/disk") || strings.HasPrefix(path, "/dev/rdisk")
}
