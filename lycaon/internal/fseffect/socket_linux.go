//go:build linux

package fseffect

import "fmt"

// socketBindPath resolves directly through the pinned parent directory fd via
// /proc/self/fd so bind stays bound to the held directory even if renamed.
func socketBindPath(parentFD int, name string) (string, error) {
	return fmt.Sprintf("/proc/self/fd/%d/%s", parentFD, name), nil
}
