package privategit

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"
)

// ErrSourceConfigUnreadable reports a source config that Git itself would refuse.
var ErrSourceConfigUnreadable = errors.New("privategit: source repository config is not valid Git config")

// WorktreeKind determines which file metadata Git can compare to its index.
type WorktreeKind uint8

const (
	CopiedWorktree WorktreeKind = iota
	MountedWorktree
)

// privateGitBaseConfig is the host's own setting for every private repository. A commit there starts no
// housekeeping, which would read the objects of all refs; newer Gits no longer go by gc.auto alone.
const privateGitBaseConfig = "[core]\n\tbare = false\n\tlogallrefupdates = true\n[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n"

// A mount presents its own inode and change time. Comparing them to the source index
// opens every file on first status. Git still reads entries as new as the index, but
// the reduced check can miss a same-size edit with the same whole-second mtime.
const mountedStatConfig = "[core]\n\tcheckStat = minimal\n\ttrustctime = false\n"

// SanitizeGitConfig rewrites a source repository's config for a private repository: it keeps
// only the keys config.PrivateGitConfig allows, written out afresh, then the host's base settings.
func SanitizeGitConfig(raw []byte, kind WorktreeKind) ([]byte, error) {
	allowed, err := privateGitConfigAllowlist()
	if err != nil {
		return nil, err
	}
	entries, err := parseGitConfig(raw)
	if err != nil {
		return nil, err
	}
	var out strings.Builder
	var section, subsection string
	open := false
	for _, e := range entries {
		if !allowed.admits(e) {
			continue
		}
		if !open || e.section != section || e.subsection != subsection {
			section, subsection, open = e.section, e.subsection, true
			out.WriteString(configHeader(section, subsection))
		}
		out.WriteString("\t" + e.variable)
		if e.hasValue {
			out.WriteString(" = " + quoteConfigValue(e.value))
		}
		out.WriteByte('\n')
	}
	out.WriteString(privateGitBaseConfig)
	if kind == MountedWorktree {
		out.WriteString(mountedStatConfig)
	}
	return []byte(out.String()), nil
}

type configEntry struct {
	section, subsection, variable string
	value                         string
	hasValue                      bool
	// hasSubsection keeps an empty subsection ([core ""], read by Git as core..x) apart from none.
	hasSubsection bool
}

// configAllowlist holds lowercase section.variable keys, with and without a subsection.
type configAllowlist struct {
	plain       map[string]bool
	subsections map[string]bool
}

func (a configAllowlist) admits(e configEntry) bool {
	key := e.section + "." + e.variable
	switch {
	case !e.hasSubsection:
		return a.plain[key]
	case e.subsection == "":
		// No allowlisted family accepts an empty name.
		return false
	default:
		return a.subsections[key]
	}
}

type privateGitConfigFile struct {
	Version int `yaml:"version"`
	Groups  []struct {
		Reason string   `yaml:"reason"`
		Keys   []string `yaml:"keys"`
	} `yaml:"groups"`
}

// subsectionPlaceholder is Git's documented spelling of a named subsection.
const subsectionPlaceholder = "<name>"

var privateGitConfigAllowlist = sync.OnceValues(func() (configAllowlist, error) {
	raw, err := config.Read(config.PrivateGitConfig)
	if err != nil {
		return configAllowlist{}, fmt.Errorf("privategit: config allowlist: %w", err)
	}
	return parsePrivateGitConfigAllowlist(raw)
})

func parsePrivateGitConfigAllowlist(raw []byte) (configAllowlist, error) {
	var file privateGitConfigFile
	if err := config.DecodeYAML(raw, &file); err != nil {
		return configAllowlist{}, fmt.Errorf("privategit: config allowlist: %w", err)
	}
	if file.Version != 1 {
		return configAllowlist{}, fmt.Errorf("privategit: config allowlist version %d is not supported", file.Version)
	}
	list := configAllowlist{plain: map[string]bool{}, subsections: map[string]bool{}}
	for _, group := range file.Groups {
		if strings.TrimSpace(group.Reason) == "" {
			return configAllowlist{}, errors.New("privategit: config allowlist group needs a reason")
		}
		for _, key := range group.Keys {
			parts := strings.Split(key, ".")
			target := list.plain
			switch {
			case len(parts) == 3 && parts[1] == subsectionPlaceholder:
				target = list.subsections
				parts = []string{parts[0], parts[2]}
			case len(parts) != 2:
				return configAllowlist{}, fmt.Errorf("privategit: config allowlist key %q is not section.variable or section.<name>.variable", key)
			}
			if !isConfigName(parts[0], false) || !isConfigName(parts[1], true) || strings.ToLower(key) != key {
				return configAllowlist{}, fmt.Errorf("privategit: config allowlist key %q is not a lowercase Git key", key)
			}
			flat := parts[0] + "." + parts[1]
			if target[flat] {
				return configAllowlist{}, fmt.Errorf("privategit: config allowlist key %q is listed twice", key)
			}
			target[flat] = true
		}
	}
	return list, nil
}

func configHeader(section, subsection string) string {
	if subsection == "" {
		return "[" + section + "]\n"
	}
	return "[" + section + " \"" + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(subsection) + "\"]\n"
}

func quoteConfigValue(value string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\t", `\t`, "\b", `\b`).Replace(value) + `"`
}
