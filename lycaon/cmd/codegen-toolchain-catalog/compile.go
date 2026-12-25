package main

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/toolchain"
	"gopkg.in/yaml.v3"
)

type catalogFile struct {
	Version         int               `yaml:"version"`
	VersionPatterns map[string]string `yaml:"version_patterns"`
	Toolchains      []entry           `yaml:"toolchains"`
}

type entry struct {
	ID                string            `yaml:"id"`
	Languages         []string          `yaml:"languages"`
	CacheEnvironment  map[string]string `yaml:"cache_environment"`
	OptOutEnvironment map[string]string `yaml:"opt_out_environment"`
	HomeEnvironment   string            `yaml:"home_environment"`
	StartupWritesHome bool              `yaml:"startup_writes_home"`
	ResidualState     []residual        `yaml:"residual_state"`
	VersionProbe      probe             `yaml:"version_probe"`
}

type residual struct {
	Base   string `yaml:"base"`
	Path   string `yaml:"path"`
	Reason string `yaml:"reason"`
}

type probe struct {
	Executable string   `yaml:"executable"`
	Args       []string `yaml:"args"`
	Pattern    string   `yaml:"pattern"`
}

type managersFile struct {
	Managers []struct {
		ID       string `yaml:"id"`
		Commands []struct {
			Executable string `yaml:"executable"`
		} `yaml:"commands"`
	} `yaml:"managers"`
}

var environmentName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// compile decodes and validates the catalog, resolving each probe's pattern.
func compile(source []byte) ([]entry, error) {
	var file catalogFile
	if err := config.DecodeYAML(source, &file); err != nil {
		return nil, fmt.Errorf("%s: %w", catalogSource, err)
	}
	if file.Version != 1 || len(file.Toolchains) == 0 {
		return nil, fmt.Errorf("%s: unsupported version or no toolchains", catalogSource)
	}
	managers, err := managerExecutables()
	if err != nil {
		return nil, err
	}
	languages := filekind.SupportedLanguages()
	ids := map[string]bool{}
	variables := map[string]string{}
	usedPatterns := map[string]bool{}
	for i := range file.Toolchains {
		e := &file.Toolchains[i]
		if e.ID == "" || ids[e.ID] {
			return nil, fmt.Errorf("toolchain %d: missing or duplicate id %q", i, e.ID)
		}
		ids[e.ID] = true
		if err := checkProbe(e, managers, file.VersionPatterns); err != nil {
			return nil, fmt.Errorf("toolchain %s: %w", e.ID, err)
		}
		usedPatterns[e.VersionProbe.Pattern] = true
		e.VersionProbe.Pattern = file.VersionPatterns[e.VersionProbe.Pattern]
		if len(e.Languages) == 0 {
			return nil, fmt.Errorf("toolchain %s declares no languages", e.ID)
		}
		for _, language := range e.Languages {
			if !slices.Contains(languages, language) {
				return nil, fmt.Errorf("toolchain %s: %q is not a supported language", e.ID, language)
			}
		}
		if err := checkVariables(e, variables); err != nil {
			return nil, fmt.Errorf("toolchain %s: %w", e.ID, err)
		}
		for _, r := range e.ResidualState {
			if !toolchain.Base(r.Base).Declared() || !relativeBelow(r.Path) || strings.TrimSpace(r.Reason) == "" {
				return nil, fmt.Errorf("toolchain %s: residual %q needs a declared base, a relative path and a reason", e.ID, r.Path)
			}
		}
	}
	for name := range file.VersionPatterns {
		if !usedPatterns[name] {
			return nil, fmt.Errorf("version pattern %s is not used", name)
		}
	}
	return file.Toolchains, nil
}

func checkProbe(e *entry, managers map[string][]string, patterns map[string]string) error {
	p := e.VersionProbe
	if executables, ok := managers[e.ID]; ok {
		if !slices.Contains(executables, p.Executable) {
			return fmt.Errorf("probe runs %q, which is not one of the manager's executables %v", p.Executable, executables)
		}
	} else if p.Executable != e.ID {
		return fmt.Errorf("id names no package-execution manager, so it must be the probe's executable, not %q", p.Executable)
	}
	if len(p.Args) == 0 {
		return fmt.Errorf("probe declares no arguments")
	}
	pattern, ok := patterns[p.Pattern]
	if !ok {
		return fmt.Errorf("probe names unknown version pattern %q", p.Pattern)
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return fmt.Errorf("version pattern %s: %w", p.Pattern, err)
	}
	if re.NumSubexp() < 1 {
		return fmt.Errorf("version pattern %s needs a capture group", p.Pattern)
	}
	return nil
}

// A variable is declared once across the catalog.
func checkVariables(e *entry, seen map[string]string) error {
	declare := func(name string) error {
		if !environmentName.MatchString(name) {
			return fmt.Errorf("%q is not an environment name", name)
		}
		if prior, ok := seen[name]; ok {
			return fmt.Errorf("%s is already declared by %s", name, prior)
		}
		seen[name] = e.ID
		return nil
	}
	for name, dir := range e.CacheEnvironment {
		if err := declare(name); err != nil {
			return err
		}
		if !relativeBelow(dir) {
			return fmt.Errorf("cache variable %s names %q, which is not a directory below the cache convention", name, dir)
		}
	}
	for name, value := range e.OptOutEnvironment {
		if err := declare(name); err != nil {
			return err
		}
		if value == "" {
			return fmt.Errorf("opt-out %s has no value", name)
		}
	}
	if e.StartupWritesHome && e.HomeEnvironment == "" {
		return fmt.Errorf("startup_writes_home requires home_environment")
	}
	if e.HomeEnvironment != "" {
		return declare(e.HomeEnvironment)
	}
	return nil
}

func relativeBelow(path string) bool {
	return path != "" && !filepath.IsAbs(path) && filepath.Clean(path) == path && path != "." && !strings.HasPrefix(path, "..")
}

func managerExecutables() (map[string][]string, error) {
	raw, err := config.ReadEmbedded(config.PackageExecutionManagers)
	if err != nil {
		return nil, err
	}
	var file managersFile
	if err := yaml.Unmarshal(raw, &file); err != nil {
		return nil, fmt.Errorf("package execution managers: %w", err)
	}
	out := map[string][]string{}
	for _, m := range file.Managers {
		for _, c := range m.Commands {
			if !slices.Contains(out[m.ID], c.Executable) {
				out[m.ID] = append(out[m.ID], c.Executable)
			}
		}
	}
	return out, nil
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
