package exec

import (
	"os"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
)

// blockedEnvKeys cannot cross into child processes.
var blockedEnvKeys = map[string]struct{}{
	"BASH_ENV":      {},
	"ENV":           {},
	"NODE_OPTIONS":  {},
	"PERL5OPT":      {},
	"RUBYOPT":       {},
	"SSLKEYLOGFILE": {},
}

// blockedEnvPrefixes are matched case-insensitively.
// LYCAON_ prefixes hold process-specific state stripped before child dispatch.
var blockedEnvPrefixes = []string{
	"LD_",
	"DYLD_",
	"GIT_",
	"LYCAON_",
}

// inlineBlockedEnvKeys are refused for inline env to prevent loader hijacking.
var inlineBlockedEnvKeys = map[string]struct{}{
	"PATH": {},
}

// reducedEnvKeys are inherited from the host into ReducedEnviron.
var reducedEnvKeys = map[string]struct{}{
	"PATH": {},
	"HOME": {}, "USER": {}, "LOGNAME": {},
	"TMPDIR": {}, "TMP": {}, "TEMP": {},
	"XDG_CACHE_HOME": {}, "XDG_CONFIG_HOME": {}, "XDG_DATA_HOME": {}, "XDG_STATE_HOME": {},
	"LANG": {}, "LANGUAGE": {}, "NO_COLOR": {},
}

// launcherDefaultEnvKeys are explicitly set by the launcher itself.
var launcherDefaultEnvKeys = map[string]struct{}{
	"TERM":        {},
	"PAGER":       {},
	ScratchDirEnv: {},
}

// IsLauncherOwnedEnvKey reports whether name collides (case-insensitively, as
// the launcher compares keys in uppercase) with any environment key the
// launcher strips, refuses on export, or sets itself.
func IsLauncherOwnedEnvKey(name string) bool {
	upper := strings.ToUpper(strings.TrimSpace(name))
	if upper == "" {
		return false
	}
	if reservedEnvKey(upper) {
		return true
	}
	if _, ok := reducedEnvKeys[upper]; ok || strings.HasPrefix(upper, "LC_") {
		return true
	}
	_, ok := launcherDefaultEnvKeys[upper]
	return ok
}

// SanitizeEnviron removes host injection and hook variables.
// A non-nil empty slice is preserved to prevent os/exec from inheriting the parent environment.
func SanitizeEnviron(entries []string) []string {
	if entries == nil {
		return nil
	}
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		key, _, ok := strings.Cut(entry, "=")
		if !ok || strings.TrimSpace(key) == "" {
			continue
		}
		upper := strings.ToUpper(key)
		if _, blocked := blockedEnvKeys[upper]; blocked {
			continue
		}
		if hasBlockedPrefix(upper) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// reservedEnvKey reports a key the host owns: a program may not set it inline.
func reservedEnvKey(upperKey string) bool {
	if _, blocked := blockedEnvKeys[upperKey]; blocked {
		return true
	}
	if _, blocked := inlineBlockedEnvKeys[upperKey]; blocked {
		return true
	}
	return hasBlockedPrefix(upperKey)
}

func hasBlockedPrefix(upperKey string) bool {
	for _, prefix := range blockedEnvPrefixes {
		if strings.HasPrefix(upperKey, prefix) {
			return true
		}
	}
	return false
}

func resolveEnv(provided []string) []string {
	if provided != nil {
		return SanitizeEnviron(provided)
	}
	return InheritedEnviron()
}

// InheritedEnviron returns sanitized variables with the resolved user PATH.
func InheritedEnviron() []string {
	return withResolvedPath(SanitizeEnviron(os.Environ()))
}

// ReducedEnviron keeps identity, base directories and locale without ambient
// credentials, and sets non-interactive terminal and pager defaults.
func ReducedEnviron() []string {
	var out []string
	for _, entry := range SanitizeEnviron(os.Environ()) {
		key, val, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(strings.TrimSpace(key))
		if _, keep := reducedEnvKeys[upper]; keep || strings.HasPrefix(upper, "LC_") {
			if val != "" && (upper == "TMPDIR" || upper == "TMP" || upper == "TEMP") {
				if canonical := fspath.CanonicalPath(val); canonical != "" {
					entry = key + "=" + canonical
				}
			}
			out = append(out, entry)
		}
	}
	out = append(out, "TERM=dumb", "PAGER=cat")
	return withResolvedPath(out)
}

// IsBaseLaunchEnvironmentKey reports whether name is held by the host's base
// launch environment (ReducedEnviron entries plus host-blocked launch keys).
func IsBaseLaunchEnvironmentKey(name string) bool {
	if name == "" {
		return false
	}
	for _, entry := range ReducedEnviron() {
		if key, _, ok := strings.Cut(entry, "="); ok && key == name {
			return true
		}
	}
	if _, blocked := blockedEnvKeys[strings.ToUpper(name)]; blocked {
		return true
	}
	return false
}

func withResolvedPath(entries []string) []string {
	value := ResolvedPathValue()
	if value == "" {
		return entries
	}
	out := make([]string, 0, len(entries)+1)
	for _, entry := range entries {
		if key, _, ok := strings.Cut(entry, "="); ok && key == "PATH" {
			continue
		}
		out = append(out, entry)
	}
	return append(out, "PATH="+value)
}
