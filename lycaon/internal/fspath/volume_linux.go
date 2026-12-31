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
		line = strings.TrimRight(line, "\r\n")
		if fields := splitASCIISpace(line); len(fields) >= 5 {
			points = append(points, unescape.Replace(fields[4]))
		}
	}
	return points
}

func splitASCIISpace(s string) []string {
	var fields []string
	for len(s) > 0 {
		for len(s) > 0 && s[0] == ' ' {
			s = s[1:]
		}
		if len(s) == 0 {
			break
		}
		i := strings.IndexByte(s, ' ')
		if i < 0 {
			fields = append(fields, s)
			break
		}
		fields = append(fields, s[:i])
		s = s[i+1:]
	}
	return fields
}
