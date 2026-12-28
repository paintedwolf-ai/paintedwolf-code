package secretmatch

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// MaxSecretVariableLength is the maximum length of a managed-secret shell variable.
const MaxSecretVariableLength = 64

var reservedShellVariables = map[string]bool{
	"IFS":          true,
	"OPTIND":       true,
	"OPTARG":       true,
	"OPTERR":       true,
	"PIPESTATUS":   true,
	"RANDOM":       true,
	"LINENO":       true,
	"SECONDS":      true,
	"BASH":         true,
	"BASH_VERSION": true,
	"SHLVL":        true,
	"PPID":         true,
	"UID":          true,
	"EUID":         true,
	"GROUPS":       true,
	"HOSTNAME":     true,
	"HOSTTYPE":     true,
	"OSTYPE":       true,
	"MACHTYPE":     true,
	"REPLY":        true,
	"PWD":          true,
	"OLDPWD":       true,
	"_":            true,
}

var reservedEnvironmentVariables = map[string]bool{
	"PATH":                true,
	"HOME":                true,
	"USER":                true,
	"LOGNAME":             true,
	"SHELL":               true,
	"TERM":                true,
	"LANG":                true,
	"LANGUAGE":            true,
	"LC_ALL":              true,
	"LC_CTYPE":            true,
	"LC_COLLATE":          true,
	"LC_MESSAGES":         true,
	"LC_MONETARY":         true,
	"LC_NUMERIC":          true,
	"LC_TIME":             true,
	"NO_COLOR":            true,
	"TMPDIR":              true,
	"TMP":                 true,
	"TEMP":                true,
	"TZ":                  true,
	"EDITOR":              true,
	"VISUAL":              true,
	"PAGER":               true,
	"XDG_CONFIG_HOME":     true,
	"XDG_DATA_HOME":       true,
	"XDG_CACHE_HOME":      true,
	"XDG_STATE_HOME":      true,
	"XDG_RUNTIME_DIR":     true,
	"BASH_ENV":            true,
	"ENV":                 true,
	"NODE_OPTIONS":        true,
	"PERL5OPT":            true,
	"RUBYOPT":             true,
	"SSLKEYLOGFILE":       true,
	"HTTP_PROXY":          true,
	"HTTPS_PROXY":         true,
	"ALL_PROXY":           true,
	"NO_PROXY":            true,
	"http_proxy":          true,
	"https_proxy":         true,
	"all_proxy":           true,
	"no_proxy":            true,
	"GIT_SSH_COMMAND":     true,
	"GIT_TERMINAL_PROMPT": true,
	"GIT_ASKPASS":         true,
	"xcrun_db":            true,
}

// IsValidSecretVariableSyntax reports whether name is a valid ASCII shell
// identifier of 1..64 characters (letters, digits, '_', not starting with a digit).
func IsValidSecretVariableSyntax(name string) bool {
	if len(name) == 0 || len(name) > MaxSecretVariableLength {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isLetter := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isLetter && c != '_' {
				return false
			}
			continue
		}
		if !isLetter && !isDigit && c != '_' {
			return false
		}
	}
	return true
}

// ReservedSecretVariableNames lists the fixed shell and environment reservations
// for variable previews. The launch environment may reserve additional names.
func ReservedSecretVariableNames() []string {
	names := maps.Clone(reservedShellVariables)
	maps.Copy(names, reservedEnvironmentVariables)
	return slices.Sorted(maps.Keys(names))
}

// ReservedSecretVariableHolder returns "shell" or "environment" if name is
// reserved by the shell language or base process environment, or "".
func ReservedSecretVariableHolder(name string) string {
	if reservedShellVariables[name] {
		return "shell"
	}
	if reservedEnvironmentVariables[name] {
		return "environment"
	}
	return ""
}

// ValidateSecretVariable checks syntax and reserved shell/environment holders.
// It returns (reason, holder, ok).
func ValidateSecretVariable(name string) (reason, holder string, ok bool) {
	return ValidateSecretVariableWithBaseEnv(name, nil)
}

// ValidateSecretVariableWithBaseEnv checks syntax, reserved shell/environment
// holders, and any additional base launch environment predicate.
func ValidateSecretVariableWithBaseEnv(name string, inBaseEnv func(string) bool) (reason, holder string, ok bool) {
	if !IsValidSecretVariableSyntax(name) {
		return "variable must be 1 to 64 ASCII letters, digits, or underscores and must not start with a digit", "", false
	}
	if h := ReservedSecretVariableHolder(name); h != "" {
		return fmt.Sprintf("variable %q is reserved by %s", name, h), h, false
	}
	if inBaseEnv != nil && inBaseEnv(name) {
		return fmt.Sprintf("variable %q is reserved by environment", name), "environment", false
	}
	return "", "", true
}

// DeriveSecretVariableName derives a deterministic ASCII shell variable name
// from a secret label: uppercase ASCII letters, preserve ASCII digits, collapse
// runs of any other characters to '_', trim '_', fall back to "SECRET" if empty,
// prefix '_' if starting with a digit, and truncate to 64 characters.
func DeriveSecretVariableName(label string) string {
	var b strings.Builder
	b.Grow(len(label))
	lastUnderscore := false
	for _, r := range label {
		switch {
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r)
			lastUnderscore = false
		case r >= 'a' && r <= 'z':
			b.WriteRune(r - ('a' - 'A'))
			lastUnderscore = false
		case r >= '0' && r <= '9':
			b.WriteRune(r)
			lastUnderscore = false
		default:
			if !lastUnderscore && b.Len() > 0 {
				b.WriteByte('_')
				lastUnderscore = true
			}
		}
	}
	stem := strings.Trim(b.String(), "_")
	if stem == "" {
		stem = "SECRET"
	}
	if stem[0] >= '0' && stem[0] <= '9' {
		stem = "_" + stem
	}
	if len(stem) > MaxSecretVariableLength {
		stem = stem[:MaxSecretVariableLength]
	}
	return stem
}

// DeriveUniqueSecretVariableName derives a variable name from label that is not
// reserved and not reported as occupied. Collisions get a _2, _3, ... suffix
// while staying within MaxSecretVariableLength, falling back through SECRET_<base>
// (1..1024) and SECRET_2..SECRET_100000. If every candidate in those bounded
// ranges is exhausted, it terminates by returning "SECRET", which does not
// guarantee uniqueness under complete exhaustion.
func DeriveUniqueSecretVariableName(label string, occupied func(string) bool) (string, bool) {
	base := DeriveSecretVariableName(label)
	taken := func(name string) bool {
		if ReservedSecretVariableHolder(name) != "" {
			return true
		}
		return occupied != nil && occupied(name)
	}
	if !taken(base) {
		return base, false
	}
	tryStem := func(stem string, maxN int) (string, bool) {
		for n := 2; n <= maxN; n++ {
			suffix := fmt.Sprintf("_%d", n)
			stemLen := min(len(stem), MaxSecretVariableLength-len(suffix))
			candidate := stem[:stemLen] + suffix
			if !taken(candidate) {
				return candidate, true
			}
		}
		return "", false
	}
	if cand, ok := tryStem(base, 1024); ok {
		return cand, true
	}
	prefixed := "SECRET_" + base
	if len(prefixed) > MaxSecretVariableLength {
		prefixed = strings.TrimRight(prefixed[:MaxSecretVariableLength], "_")
	}
	if !taken(prefixed) {
		return prefixed, true
	}
	if cand, ok := tryStem(prefixed, 1024); ok {
		return cand, true
	}
	if cand, ok := tryStem("SECRET", 100000); ok {
		return cand, true
	}
	return "SECRET", true
}
