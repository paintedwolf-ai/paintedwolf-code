package main

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

var (
	versionLikePattern = regexp.MustCompile(`^v?\d+(\.\d+)+([+-][0-9A-Za-z.-]+)?$`)
	digitRuns          = regexp.MustCompile(`\d+`)
	commitPattern      = regexp.MustCompile(`^[0-9a-f]{40}$`)
	shortCommitPattern = regexp.MustCompile(`^[0-9a-f]{7,40}$`)
)

func versionLike(s string) bool {
	return versionLikePattern.MatchString(s)
}

// compareVersions compares numeric runs across release strings.
func compareVersions(a, b string) int {
	x, y := digitRuns.FindAllString(a, -1), digitRuns.FindAllString(b, -1)
	for i := 0; i < len(x) || i < len(y); i++ {
		var p, q uint64
		if i < len(x) {
			p, _ = strconv.ParseUint(x[i], 10, 64)
		}
		if i < len(y) {
			q, _ = strconv.ParseUint(y[i], 10, 64)
		}
		switch {
		case p < q:
			return -1
		case p > q:
			return 1
		}
	}
	return 0
}

// sameVersion treats a leading v and an abbreviated commit as equal.
func sameVersion(a, b string) bool {
	a, b = strings.TrimPrefix(a, "v"), strings.TrimPrefix(b, "v")
	if a == "" || b == "" {
		return false
	}
	return a == b || (shortCommitPattern.MatchString(a) && shortCommitPattern.MatchString(b) &&
		(strings.HasPrefix(a, b) || strings.HasPrefix(b, a)))
}

func display(s string) string {
	if commitPattern.MatchString(s) {
		return s[:10]
	}
	return s
}

// cargoMatches evaluates every comma-separated comparator of a Cargo version
// requirement and returns an error for any comparator it cannot parse.
func cargoMatches(req, version string) (bool, error) {
	baseVersion, _, _ := strings.Cut(version, "+")
	isPrerelease := strings.Contains(baseVersion, "-")
	trimmed := strings.TrimSpace(req)
	if trimmed == "" {
		return !isPrerelease, nil
	}
	v, vParts, ok := parseTriple(baseVersion)
	parts := strings.Split(trimmed, ",")
	matched := !isPrerelease && ok && vParts > 0
	for _, raw := range parts {
		comp := strings.TrimSpace(raw)
		if comp == "" {
			return false, fmt.Errorf("unsupported Cargo version requirement %q", req)
		}
		compMatch, err := matchCargoComparator(comp, v)
		if err != nil {
			return false, fmt.Errorf("unsupported Cargo version requirement %q: %w", req, err)
		}
		if !compMatch {
			matched = false
		}
	}
	return matched, nil
}

func matchCargoComparator(comp string, v [3]int) (bool, error) {
	if comp == "*" {
		return true, nil
	}
	if strings.HasSuffix(comp, ".*") || strings.HasSuffix(comp, ".x") || strings.HasSuffix(comp, ".X") {
		prefix := comp[:len(comp)-2]
		r, parts, ok := parseTriple(prefix)
		if !ok || parts > 2 {
			return false, fmt.Errorf("invalid wildcard %q", comp)
		}
		return v[0] == r[0] && (parts < 2 || v[1] == r[1]), nil
	}
	switch {
	case strings.HasPrefix(comp, ">="):
		r, _, ok := parseTriple(comp[2:])
		if !ok {
			return false, fmt.Errorf("invalid comparator %q", comp)
		}
		return compareTriples(v, r) >= 0, nil
	case strings.HasPrefix(comp, "<="):
		r, parts, ok := parseTriple(comp[2:])
		if !ok {
			return false, fmt.Errorf("invalid comparator %q", comp)
		}
		switch parts {
		case 1:
			return v[0] <= r[0], nil
		case 2:
			return v[0] < r[0] || (v[0] == r[0] && v[1] <= r[1]), nil
		default:
			return compareTriples(v, r) <= 0, nil
		}
	case strings.HasPrefix(comp, ">"):
		r, parts, ok := parseTriple(comp[1:])
		if !ok {
			return false, fmt.Errorf("invalid comparator %q", comp)
		}
		switch parts {
		case 1:
			return v[0] > r[0], nil
		case 2:
			return v[0] > r[0] || (v[0] == r[0] && v[1] > r[1]), nil
		default:
			return compareTriples(v, r) > 0, nil
		}
	case strings.HasPrefix(comp, "<"):
		r, _, ok := parseTriple(comp[1:])
		if !ok {
			return false, fmt.Errorf("invalid comparator %q", comp)
		}
		return compareTriples(v, r) < 0, nil
	case strings.HasPrefix(comp, "="):
		r, parts, ok := parseTriple(comp[1:])
		if !ok {
			return false, fmt.Errorf("invalid comparator %q", comp)
		}
		return v[0] == r[0] && (parts < 2 || v[1] == r[1]) && (parts < 3 || v[2] == r[2]), nil
	case strings.HasPrefix(comp, "~"):
		r, parts, ok := parseTriple(comp[1:])
		if !ok {
			return false, fmt.Errorf("invalid comparator %q", comp)
		}
		return compareTriples(v, r) >= 0 && v[0] == r[0] && (parts < 2 || v[1] == r[1]), nil
	case strings.HasPrefix(comp, "^"):
		r, parts, ok := parseTriple(comp[1:])
		if !ok {
			return false, fmt.Errorf("invalid comparator %q", comp)
		}
		return matchCaret(v, r, parts), nil
	default:
		r, parts, ok := parseTriple(comp)
		if !ok {
			return false, fmt.Errorf("invalid comparator %q", comp)
		}
		return matchCaret(v, r, parts), nil
	}
}

func matchCaret(v, r [3]int, parts int) bool {
	if compareTriples(v, r) < 0 {
		return false
	}
	switch {
	case r[0] > 0 || parts == 1:
		return v[0] == r[0]
	case r[1] > 0 || parts == 2:
		return v[0] == 0 && v[1] == r[1]
	default:
		return v == r
	}
}

func parseTriple(s string) ([3]int, int, bool) {
	var out [3]int
	s = strings.TrimSpace(s)
	if s == "" {
		return out, 0, false
	}
	fields := strings.Split(s, ".")
	if len(fields) > 3 {
		return out, 0, false
	}
	for i, field := range fields {
		if field == "" {
			return out, 0, false
		}
		for j := 0; j < len(field); j++ {
			if field[j] < '0' || field[j] > '9' {
				return out, 0, false
			}
		}
		n, err := strconv.Atoi(field)
		if err != nil {
			return out, 0, false
		}
		out[i] = n
	}
	return out, len(fields), true
}

func compareTriples(a, b [3]int) int {
	for i := range a {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}
