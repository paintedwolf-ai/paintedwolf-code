//go:build !darwin && !linux

package confine

import "fmt"

// Available reports whether per-command confinement is enforced.
func Available() bool { return false }

// SupportedRoutes captures the routes admitted by the current platform boundary.
func SupportedRoutes() RouteSupport {
	return RouteSupport{}
}

func renderProfile(Confinement, sbplProfile) (string, error) {
	return "", fmt.Errorf("per-command sandbox not implemented on this platform")
}

// applyAndExec fails on unsupported platforms.
func applyAndExec([]byte, string, []string) error {
	return fmt.Errorf("per-command sandbox not implemented on this platform")
}
