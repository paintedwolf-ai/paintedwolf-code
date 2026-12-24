package pkgregistry

import (
	"errors"
	"net/url"
	"strings"

	"github.com/BurntSushi/toml"
	"gopkg.in/yaml.v3"
)

// ErrUnreadableSettings reports settings in a form the host does not read.
var ErrUnreadableSettings = errors.New("the settings are in a form the host does not read")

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
			return Settings{}, ErrUnreadableSettings
		}
		key, value, _ := strings.Cut(line, "=")
		key, value = unquoted(key), unquoted(value)
		scope, scoped := strings.CutSuffix(key, ":registry")
		scoped = scoped && strings.HasPrefix(scope, "@")
		if key != "registry" && !scoped {
			// A key built from a variable could be any key.
			if strings.Contains(key, "${") {
				return Settings{}, ErrUnreadableSettings
			}
			continue
		}
		address, err := registryAddress(value)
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
			if strings.HasPrefix(text, "[") {
				section, key = strings.Trim(text, "[]"), ""
				continue
			}
			at := strings.IndexAny(text, "=:")
			if at < 0 {
				return Settings{}, ErrUnreadableSettings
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
			address, err := registryAddress(value)
			if err != nil || (out.Default != "" && out.Default != address) {
				return Settings{}, ErrUnreadableSettings
			}
			out.Default = address
		case "extra-index-url", "find-links":
			for _, item := range strings.Fields(value) {
				address, err := registryAddress(item)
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

// registryAddress accepts a plain web address and drops a sign-in from it.
func registryAddress(raw string) (string, error) {
	if strings.Contains(raw, "${") {
		return "", ErrUnreadableSettings
	}
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Hostname() == "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", ErrUnreadableSettings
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
		return Settings{}, ErrUnreadableSettings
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
		return Settings{}, ErrUnreadableSettings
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
		if out.Default, err = registryAddress(fallback); err != nil {
			return Settings{}, err
		}
	}
	for scope, named := range scopes {
		if named == "" {
			continue
		}
		if out.Scopes[scope], err = registryAddress(named); err != nil {
			return Settings{}, err
		}
	}
	return out, nil
}
