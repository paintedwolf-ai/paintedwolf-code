package fspath

import (
	"os"
	"strings"
)

// MountPoints lists where volumes are mounted, without asking any of them.
func MountPoints() ([]string, error) {
	raw, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	return parseMountPoints(string(raw)), nil
}

func parseMountPoints(mountinfo string) []string {
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	var points []string
	for line := range strings.Lines(mountinfo) {
		if fields := strings.Fields(line); len(fields) >= 5 {
			points = append(points, unescape.Replace(fields[4]))
		}
	}
	return points
}
