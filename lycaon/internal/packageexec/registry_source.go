package packageexec

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/pkgregistry"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/pkg/api"
)

// registryFile is one settings file in which a manager may name registries.
type registryFile struct {
	// Path starts with ~/ for the person's file; otherwise it is a file name
	// looked for from the command's folder up to the project.
	Path string `yaml:"path"`
	// Reader is a key of registryReaders or none, which refuses the run.
	Reader string `yaml:"reader"`
	// Executables limits the file to these programs of the manager.
	Executables []string `yaml:"executables"`
}

var registryReaders = map[string]func([]byte) (pkgregistry.Settings, error){
	"npmrc":   pkgregistry.ParseNpmrc,
	"yarnrc":  pkgregistry.ParseYarnrc,
	"bunfig":  pkgregistry.ParseBunfig,
	"pip":     pkgregistry.ParsePipConfig,
	"maven":   pkgregistry.ParseMavenSettings,
	"nuget":   pkgregistry.ParseNugetConfig,
	"bundler": pkgregistry.ParseBundlerConfig,
}

// RegistryRefusalReason says why the registry of a package run is not settled.
type RegistryRefusalReason string

const (
	// RegistryNotNamed: the settings name a registry the command does not.
	RegistryNotNamed RegistryRefusalReason = "not_named"
	// RegistryUnreadable: the host cannot read which registry the file names.
	RegistryUnreadable RegistryRefusalReason = "unreadable"
	// RegistryConflict: two settings files name different registries.
	RegistryConflict RegistryRefusalReason = "conflict"
	// RegistryUnsupported: the manager cannot be given these registries.
	RegistryUnsupported RegistryRefusalReason = "unsupported"
)

// RegistryRefusal stops a run whose package could come from the wrong registry.
type RegistryRefusal struct {
	Reason  RegistryRefusalReason
	Manager string
	// File is where the registry is named, home-relative for the person's file.
	File string
	// Address is the registry the command would have to name, when known.
	Address string
	// Flag is the manager's own way to name it.
	Flag string
}

// registrySettings are a manager's merged settings and the file of each entry.
type registrySettings struct {
	pkgregistry.Settings
	defaultFile, extraFile string
	scopeFiles             map[string]string
}

// readRegistrySettings merges the settings files a manager reads. A registry
// named differently in two of them is a conflict, since the closed file cannot
// take part in the manager's own order of precedence.
func readRegistrySettings(m manager, rule commandRule, home, folder, project string) (registrySettings, *RegistryRefusal) {
	out := registrySettings{Settings: pkgregistry.Settings{Scopes: map[string]string{}}, scopeFiles: map[string]string{}}
	for _, declared := range m.RegistryFiles {
		if len(declared.Executables) > 0 && !slices.Contains(declared.Executables, rule.Executable) {
			continue
		}
		for _, path := range registryFilePaths(declared.Path, home, folder, project) {
			raw, err := os.ReadFile(path) // #nosec G304 -- a declared settings file in the home folder or project
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			refuse := func(reason RegistryRefusalReason) *RegistryRefusal {
				return &RegistryRefusal{Reason: reason, Manager: m.ID, File: declared.Path, Flag: rule.registryFlag(false)}
			}
			if err != nil {
				return out, refuse(RegistryUnreadable)
			}
			read, ok := registryReaders[declared.Reader]
			if !ok {
				return out, refuse(RegistryUnreadable)
			}
			named, err := read(raw)
			if err != nil {
				return out, refuse(RegistryUnreadable)
			}
			if named.Default != "" {
				if out.Default != "" && out.Default != named.Default {
					return out, refuse(RegistryConflict)
				}
				out.Default, out.defaultFile = named.Default, declared.Path
			}
			for scope, address := range named.Scopes {
				if prior := out.Scopes[scope]; prior != "" && prior != address {
					return out, refuse(RegistryConflict)
				}
				out.Scopes[scope], out.scopeFiles[scope] = address, declared.Path
			}
			if len(named.Extra) > 0 {
				out.Extra, out.extraFile = append(out.Extra, named.Extra...), declared.Path
			}
		}
	}
	return out, nil
}

// registryFilePaths lists where a declared file may lie. A project file counts
// in the command's folder and in every folder above it within the project.
func registryFilePaths(declared, home, folder, project string) []string {
	if rest, ok := strings.CutPrefix(declared, "~/"); ok {
		if home == "" {
			return nil
		}
		return []string{filepath.Join(home, rest)}
	}
	if project == "" {
		return nil
	}
	project = filepath.Clean(project)
	folder = filepath.Clean(folder)
	if rel, err := filepath.Rel(project, folder); err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		folder = project
	}
	var out []string
	for ; ; folder = filepath.Dir(folder) {
		out = append(out, filepath.Join(folder, declared))
		if folder == project || filepath.Dir(folder) == folder {
			return out
		}
	}
}

// settleRegistries decides which registry each package of a match comes from,
// from the command first and the settings second. It returns the private
// registry of each package, empty for the public one, and the variables that
// tell the manager about registries of names it may meet on the way.
func (m classified) settleRegistries(settings registrySettings, unknown *RegistryRefusal) (map[string]string, []string, *RegistryRefusal) {
	refuse := func(reason RegistryRefusalReason, file, address, flag string) (map[string]string, []string, *RegistryRefusal) {
		return nil, nil, &RegistryRefusal{Reason: reason, Manager: m.manager.ID, File: file, Address: address, Flag: flag}
	}
	private := func(address string) bool {
		return address != "" && !slices.Contains(m.manager.registryHosts, registryHost(address))
	}
	named := func(address string) bool { return slices.Contains(m.registryHosts, registryHost(address)) }

	fallback := ""
	for _, address := range m.registryAddresses {
		if private(address) {
			fallback = address
		}
	}
	if m.unreadSource != "" {
		unknown = &RegistryRefusal{Reason: RegistryUnreadable, Manager: m.manager.ID, File: m.unreadSource, Flag: m.rule.registryFlag(false)}
	}
	if unknown != nil {
		// The command settles the default registry. A scope may still have its own.
		if !m.replacesDefault {
			return nil, nil, unknown
		}
		registries := map[string]string{}
		for _, spec := range m.packages {
			name, _ := splitPackageSpec(m.manager.SpecSyntax, spec, m.version)
			if fallback == "" && strings.HasPrefix(name, "@") {
				return refuse(unknown.Reason, unknown.File, "", "")
			}
			registries[name] = fallback
		}
		return registries, nil, nil
	}
	if private(settings.Default) && !m.replacesDefault {
		return refuse(RegistryNotNamed, settings.defaultFile, settings.Default, m.rule.registryFlag(false))
	}
	for _, address := range settings.Extra {
		if private(address) && !named(address) {
			return refuse(RegistryNotNamed, settings.extraFile, address, m.rule.registryFlag(true))
		}
	}
	var environment []string
	for _, scope := range slices.Sorted(maps.Keys(settings.Scopes)) {
		address := settings.Scopes[scope]
		if m.manager.ScopeEnvironment == "" {
			if private(address) {
				return refuse(RegistryUnsupported, settings.scopeFiles[scope], address, "")
			}
			continue
		}
		environment = append(environment, strings.ReplaceAll(m.manager.ScopeEnvironment, "{scope}", scope)+"="+address)
	}
	registries := map[string]string{}
	for _, spec := range m.packages {
		name, _ := splitPackageSpec(m.manager.SpecSyntax, spec, m.version)
		scope, _, _ := strings.Cut(name, "/")
		address, scoped := settings.Scopes[scope]
		switch {
		case !scoped:
			registries[name] = fallback
		case !private(address):
			registries[name] = ""
		case !named(address):
			return refuse(RegistryNotNamed, settings.scopeFiles[scope], address, m.rule.registryFlag(false))
		default:
			registries[name] = address
		}
	}
	return registries, environment, nil
}

// unreadRegistrySource returns the variable or flag with which a command may
// name a registry the host does not read.
func (m manager) unreadRegistrySource(variables, args []string) string {
	for _, variable := range variables {
		lower := strings.ToLower(variable)
		scoped := strings.HasPrefix(lower, "npm_config_@") && m.ScopeEnvironment != ""
		if scoped || slices.Contains(m.RegistryEnvironment, lower) {
			return variable
		}
	}
	for _, arg := range args {
		if arg == "--" {
			break
		}
		if key, _, _ := strings.Cut(arg, "="); slices.Contains(m.SettingsFlags, key) {
			return key
		}
	}
	return ""
}

// registryFlag is the first flag with which the command names a registry:
// beside the default one when added is set, otherwise instead of it.
func (r commandRule) registryFlag(added bool) string {
	for _, flag := range r.RegistryFlags {
		if slices.Contains(r.AddedRegistryFlags, flag) == added {
			return flag
		}
	}
	return ""
}

// fromPrivateRegistry records a package the host asks nobody about.
func (p *Package) fromPrivateRegistry(address string) {
	p.Registry = address
	p.Status = api.PackageIdentityUnsupported
	p.StatusDetail = "This package comes from a private registry. There are no public facts about it, and its name was not looked up."
	p.ResolutionNonce = resolutionNonce()
}

// requireRegistryDeclarations refuses a shipped catalog that closes a registry
// file without saying whether it decides where packages come from.
func (c *catalog) requireRegistryDeclarations(sensitive *sensitivepath.Catalog) error {
	for _, location := range sensitive.Locations() {
		if location.ID != "registry-credentials" {
			continue
		}
		for _, path := range location.Paths {
			if _, declared := c.registryPaths[path]; !declared {
				return fmt.Errorf("package execution catalog: closed registry file %q is neither a registry file nor a token file", path)
			}
		}
		return nil
	}
	return errors.New("package execution catalog: the closed registry files are missing")
}
