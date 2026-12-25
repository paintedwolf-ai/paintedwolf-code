// Package registrysettings reads which registries package managers' own
// settings files name.
package registrysettings

import (
	"encoding/xml"
	"errors"
	"io/fs"
	"net/url"
	"os"
	"strings"

	"github.com/BurntSushi/toml"
	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/pkgregistry"
)

// NoReader declares a file whose format the host does not read.
const NoReader = "none"

var readers = map[string]func([]byte) (Settings, error){
	"npmrc":   ParseNpmrc,
	"yarnrc":  ParseYarnrc,
	"bunfig":  ParseBunfig,
	"pip":     ParsePipConfig,
	"maven":   ParseMavenSettings,
	"nuget":   ParseNugetConfig,
	"bundler": ParseBundlerConfig,
}

// Declarable reports whether a catalog may name reader.
func Declarable(reader string) bool {
	_, known := readers[reader]
	return known || reader == NoReader
}

// Read reads the settings file at path. A missing file names nothing.
func Read(path, reader string) (Settings, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- a declared settings file in the home folder or project
	if errors.Is(err, fs.ErrNotExist) {
		return Settings{}, nil
	}
	read, known := readers[reader]
	if !known {
		return Settings{}, ProblemNoReader
	}
	if err != nil {
		return Settings{}, ProblemAccess
	}
	return read(raw)
}

// SettingsProblem says why the host cannot tell which registry settings name.
type SettingsProblem string

const (
	// ProblemFormat: the file is not in its manager's format.
	ProblemFormat SettingsProblem = "format"
	// ProblemVariable: a registry is built from a variable.
	ProblemVariable SettingsProblem = "variable"
	// ProblemAddress: a registry is not a plain web address.
	ProblemAddress SettingsProblem = "address"
	// ProblemSeveral: one file names several default registries.
	ProblemSeveral SettingsProblem = "several"
	// ProblemAccess: the host cannot open the file.
	ProblemAccess SettingsProblem = "access"
	// ProblemNoReader: the host does not read this manager's format.
	ProblemNoReader SettingsProblem = "no_reader"
)

func (p SettingsProblem) Error() string { return "package registry settings: " + string(p) }

// Settings are the registries a package manager's own settings name. Addresses
// never carry a sign-in.
type Settings struct {
	// Default replaces the public registry.
	Default string
	// Extra are searched beside the default one.
	Extra []string
	// Scopes maps a name prefix such as "@acme" to its registry.
	Scopes map[string]string
}

// ParseNpmrc reads the registries of an .npmrc file.
func ParseNpmrc(raw []byte) (Settings, error) {
	out := Settings{Scopes: map[string]string{}}
	for _, line := range settingLines(raw) {
		if strings.HasPrefix(line, "[") {
			return Settings{}, ProblemFormat
		}
		key, value, _ := strings.Cut(line, "=")
		key, value = unquoted(key), unquoted(value)
		scope, scoped := strings.CutSuffix(key, ":registry")
		scoped = scoped && strings.HasPrefix(scope, "@")
		if key != "registry" && !scoped {
			// A key built from a variable could be any key.
			if strings.Contains(key, "${") {
				return Settings{}, ProblemVariable
			}
			continue
		}
		address, err := Address(value)
		if err != nil {
			return Settings{}, err
		}
		if scoped {
			out.Scopes[scope] = address
		} else {
			out.Default = address
		}
	}
	return out, nil
}

// ParsePipConfig reads the package indexes of a pip configuration file.
func ParsePipConfig(raw []byte) (Settings, error) {
	var out Settings
	section, key := "", ""
	for _, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		text := strings.TrimSpace(line)
		if text == "" || strings.HasPrefix(text, "#") || strings.HasPrefix(text, ";") {
			continue
		}
		value := text
		continued := line[0] == ' ' || line[0] == '\t'
		if !continued {
			if name, header := strings.CutPrefix(text, "["); header {
				name, closed := strings.CutSuffix(name, "]")
				if !closed {
					return Settings{}, ProblemFormat
				}
				section, key = name, ""
				continue
			}
			at := strings.IndexAny(text, "=:")
			if at < 0 {
				return Settings{}, ProblemFormat
			}
			key = strings.ReplaceAll(strings.ToLower(strings.TrimSpace(text[:at])), "_", "-")
			value = strings.TrimSpace(text[at+1:])
		}
		if section != "global" && section != "install" {
			continue
		}
		switch key {
		case "index-url":
			if value == "" {
				continue
			}
			address, err := Address(value)
			if err != nil {
				return Settings{}, err
			}
			if out.Default != "" && out.Default != address {
				return Settings{}, ProblemSeveral
			}
			out.Default = address
		case "extra-index-url", "find-links":
			for _, item := range strings.Fields(value) {
				address, err := Address(item)
				if err != nil {
					return Settings{}, err
				}
				out.Extra = append(out.Extra, address)
			}
		}
	}
	return out, nil
}

func settingLines(raw []byte) []string {
	var out []string
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") && !strings.HasPrefix(line, ";") {
			out = append(out, line)
		}
	}
	return out
}

func unquoted(value string) string {
	value = strings.TrimSpace(value)
	if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
		return value[1 : len(value)-1]
	}
	return value
}

// Address reads a registry address and drops a sign-in from it.
func Address(raw string) (string, error) {
	if strings.Contains(raw, "${") {
		return "", ProblemVariable
	}
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Hostname() == "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", ProblemAddress
	}
	parsed.User = nil
	parsed.Host = strings.ToLower(parsed.Host)
	return strings.TrimRight(parsed.String(), "/") + "/", nil
}

// ParseYarnrc reads the registries of a .yarnrc.yml file.
func ParseYarnrc(raw []byte) (Settings, error) {
	var file struct {
		Server string `yaml:"npmRegistryServer"`
		Scopes map[string]struct {
			Server string `yaml:"npmRegistryServer"`
		} `yaml:"npmScopes"`
	}
	if err := yaml.Unmarshal(raw, &file); err != nil {
		return Settings{}, ProblemFormat
	}
	scopes := map[string]string{}
	for name, scope := range file.Scopes {
		scopes["@"+strings.TrimPrefix(name, "@")] = scope.Server
	}
	return settingsFrom(file.Server, scopes)
}

// ParseBunfig reads the registries of a bunfig.toml file.
func ParseBunfig(raw []byte) (Settings, error) {
	var file struct {
		Install struct {
			Registry any            `toml:"registry"`
			Scopes   map[string]any `toml:"scopes"`
		} `toml:"install"`
	}
	if err := toml.Unmarshal(raw, &file); err != nil {
		return Settings{}, ProblemFormat
	}
	address := func(value any) string {
		if table, ok := value.(map[string]any); ok {
			value = table["url"]
		}
		if value == nil {
			return ""
		}
		text, ok := value.(string)
		if !ok {
			return "unreadable"
		}
		return text
	}
	scopes := map[string]string{}
	for name, scope := range file.Install.Scopes {
		scopes["@"+strings.TrimPrefix(name, "@")] = address(scope)
	}
	return settingsFrom(address(file.Install.Registry), scopes)
}

func settingsFrom(fallback string, scopes map[string]string) (Settings, error) {
	out := Settings{Scopes: map[string]string{}}
	var err error
	if fallback != "" {
		if out.Default, err = Address(fallback); err != nil {
			return Settings{}, err
		}
	}
	for scope, named := range scopes {
		if named == "" {
			continue
		}
		if out.Scopes[scope], err = Address(named); err != nil {
			return Settings{}, err
		}
	}
	return out, nil
}

// ParseMavenSettings reads the mirrors and repositories of a Maven settings.xml.
func ParseMavenSettings(raw []byte) (Settings, error) {
	type repository struct {
		URL string `xml:"url"`
	}
	var file struct {
		XMLName  xml.Name     `xml:"settings"`
		Mirrors  []repository `xml:"mirrors>mirror"`
		Profiles []struct {
			Repositories []repository `xml:"repositories>repository"`
			Plugins      []repository `xml:"pluginRepositories>pluginRepository"`
		} `xml:"profiles>profile"`
	}
	if err := xml.Unmarshal(raw, &file); err != nil {
		return Settings{}, ProblemFormat
	}
	var mirrors, extra []string
	for _, mirror := range file.Mirrors {
		mirrors = append(mirrors, mirror.URL)
	}
	for _, profile := range file.Profiles {
		for _, named := range append(profile.Repositories, profile.Plugins...) {
			extra = append(extra, named.URL)
		}
	}
	return settingsFromLists(mirrors, extra)
}

// ParseNugetConfig reads the package sources of a NuGet.Config. A listed public
// source is the default; otherwise the first source is.
func ParseNugetConfig(raw []byte) (Settings, error) {
	var file struct {
		XMLName xml.Name `xml:"configuration"`
		Sources []struct {
			Value string `xml:"value,attr"`
		} `xml:"packageSources>add"`
	}
	if err := xml.Unmarshal(raw, &file); err != nil {
		return Settings{}, ProblemFormat
	}
	registries, err := pkgregistry.Bundled()
	if err != nil {
		return Settings{}, err
	}
	var defaults, extra []string
	for _, source := range file.Sources {
		parsed, err := url.Parse(source.Value)
		if err != nil {
			return Settings{}, ProblemAddress
		}
		if _, public := registries.ForHost(strings.ToLower(parsed.Hostname())); public && len(defaults) == 0 {
			defaults = append(defaults, source.Value)
		} else {
			extra = append(extra, source.Value)
		}
	}
	if len(defaults) == 0 && len(extra) > 0 {
		defaults, extra = extra[:1], extra[1:]
	}
	return settingsFromLists(defaults, extra)
}

// ParseBundlerConfig reads the gem mirrors of a Bundler configuration file.
func ParseBundlerConfig(raw []byte) (Settings, error) {
	var file map[string]any
	if err := yaml.Unmarshal(raw, &file); err != nil {
		return Settings{}, ProblemFormat
	}
	var mirrors []string
	for key, value := range file {
		if !strings.HasPrefix(key, "BUNDLE_MIRROR__") || strings.HasSuffix(key, "__FALLBACK_TIMEOUT") {
			continue
		}
		mirror, ok := value.(string)
		if !ok {
			return Settings{}, ProblemFormat
		}
		mirrors = append(mirrors, mirror)
	}
	return settingsFromLists(mirrors, nil)
}

// settingsFromLists accepts one default registry; several are not settled.
func settingsFromLists(defaults, extra []string) (Settings, error) {
	var out Settings
	for _, named := range defaults {
		address, err := Address(named)
		if err != nil {
			return Settings{}, err
		}
		if out.Default != "" && out.Default != address {
			return Settings{}, ProblemSeveral
		}
		out.Default = address
	}
	for _, named := range extra {
		address, err := Address(named)
		if err != nil {
			return Settings{}, err
		}
		out.Extra = append(out.Extra, address)
	}
	return out, nil
}
