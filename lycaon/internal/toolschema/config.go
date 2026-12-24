package toolschema

import (
	"bytes"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/config"
)

// toolNameStem validates tool names used as schema filenames.
var toolNameStem = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

const PythonSecretClause = "python_resolves_secrets"

var validDescriptionEffectKeys = []string{
	"mutation", "external_exec", "external_exec_read", "external_exec_selector", "network_egress", PythonSecretClause,
}

// Config is the merged in-memory tool schema catalog (name → Entry).
type Config struct {
	Tools map[string]Entry `yaml:"tools"`
}

// Entry describes model-facing metadata for one tool.
// On disk, unit files place these fields at the document root (no tools: wrapper).
type Entry struct {
	Description        string            `yaml:"description"`
	DescriptionEffects map[string]string `yaml:"description_effects,omitempty"`
	Tags               []string          `yaml:"tags,omitempty"`
	// SaveAs declares the tool a save_as producer: when the turn allows it,
	// the host offers save_as to file the tool's full result in session scratch.
	SaveAs bool           `yaml:"save_as,omitempty"`
	Schema map[string]any `yaml:"schema"`
	// ConditionKinds declares host properties of the condition kinds a wait
	// or watch schema enumerates.
	ConditionKinds map[string]ConditionKind `yaml:"x-paintedwolf-condition-kinds,omitempty"`
	// Egress holds the schema's argument egress declarations, removed from Schema.
	Egress map[string]ArgumentEgress `yaml:"-"`
	// PathArguments declares the only schema arguments reviewed as files.
	PathArguments []string `yaml:"path_arguments,omitempty"`
}

// Meta is registry-facing tool metadata derived from config.
type Meta struct {
	Name               string
	Description        string
	DescriptionEffects map[string]string
	Tags               []string
	ArgsSchema         map[string]any
}

// ValidToolName reports whether name is a legal tools/schemas/<name> stem.
func ValidToolName(name string) bool {
	return toolNameStem.MatchString(strings.TrimSpace(name))
}

// ParseEntry unmarshals tool name's unit body (Entry at document root) and fills
// its capability_request from the shared field schemas.
func ParseEntry(name string, data []byte) (Entry, error) {
	entry, err := parseEntry(data)
	if err != nil {
		return Entry{}, err
	}
	if err := refuseNullKeys(entry.Schema, "schema"); err != nil {
		return Entry{}, err
	}
	entry.Schema, entry.Egress, err = extractEgress(entry.Schema)
	if err != nil {
		return Entry{}, err
	}
	if err := entry.checkPathArguments(); err != nil {
		return Entry{}, err
	}
	return entry.withCapabilityRequest(name)
}

func parseEntry(data []byte) (Entry, error) {
	var entry Entry
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&entry); err != nil {
		return Entry{}, err
	}
	if strings.TrimSpace(entry.Description) == "" && entry.Schema == nil {
		return Entry{}, fmt.Errorf("empty tool schema entry")
	}
	for k := range entry.DescriptionEffects {
		if !slices.Contains(validDescriptionEffectKeys, k) {
			return Entry{}, fmt.Errorf("unknown description_effects key %q", k)
		}
	}
	if err := validateConditionKinds(entry); err != nil {
		return Entry{}, err
	}
	return entry, nil
}

// LoadSchemaDirWithOperations loads a tool schema directory and the native
// operation schemas beside it.
func LoadSchemaDirWithOperations(dir string) (*Config, error) {
	callable, err := LoadSchemaDir(dir)
	if err != nil {
		return nil, err
	}
	operations, err := LoadSchemaDir(filepath.Join(filepath.Dir(dir), "operation-schemas"))
	if err != nil {
		return nil, err
	}
	return Merge(callable, operations)
}

// Merge combines schema sets; one name has one schema.
func Merge(sets ...*Config) (*Config, error) {
	out := map[string]Entry{}
	for _, set := range sets {
		if set == nil {
			continue
		}
		for name, entry := range set.Tools {
			if _, taken := out[name]; taken {
				return nil, fmt.Errorf("schema %q declared twice", name)
			}
			out[name] = entry
		}
	}
	return ConfigFromEntries(out), nil
}

// ConfigFromEntries builds Config from name → Entry (names already validated).
func ConfigFromEntries(entries map[string]Entry) *Config {
	out := make(map[string]Entry, len(entries))
	for name, entry := range entries {
		out[name] = entry
	}
	return &Config{Tools: out}
}

// refuseNullKeys fails for any schema key whose value is null. A JSON Schema
// keyword never needs one; YAML yields one when unquoted flow text holds a
// separator, which would silently cut a model-facing description.
func refuseNullKeys(value any, path string) error {
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			if child == nil {
				return fmt.Errorf("%s/%s: null value", path, key)
			}
			if err := refuseNullKeys(child, path+"/"+key); err != nil {
				return err
			}
		}
	case []any:
		for i, child := range v {
			if err := refuseNullKeys(child, fmt.Sprintf("%s/%d", path, i)); err != nil {
				return err
			}
		}
	}
	return nil
}

// LoadSchemaDir walks dir for *.yaml Entry-at-root files (same on-disk shape as pack units).
func LoadSchemaDir(dir string) (*Config, error) {
	cfg, err := loadSchemaFS(os.DirFS(dir), ".")
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	return cfg, nil
}

// LoadBundled reads the stock pack's tool and operation schemas from the
// bundled configuration tree.
func LoadBundled() (*Config, error) {
	fsys := config.Source()
	callable, err := loadSchemaFS(fsys, config.ToolSchemasDir.String())
	if err != nil {
		return nil, err
	}
	operations, err := loadSchemaFS(fsys, config.PlatformTools.Join("operation-schemas").String())
	if err != nil {
		return nil, err
	}
	return Merge(callable, operations)
}

func loadSchemaFS(fsys fs.FS, dir string) (*Config, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, err
	}
	out := make(map[string]Entry)
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if !strings.HasSuffix(name, ".yaml") && !strings.HasSuffix(name, ".yml") {
			continue
		}
		stem := strings.TrimSuffix(strings.TrimSuffix(name, ".yaml"), ".yml")
		if !ValidToolName(stem) {
			return nil, fmt.Errorf("invalid tool schema stem %q in %s", stem, dir)
		}
		data, err := fs.ReadFile(fsys, path.Join(dir, name))
		if err != nil {
			return nil, err
		}
		entry, err := ParseEntry(stem, data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if _, dup := out[stem]; dup {
			return nil, fmt.Errorf("duplicate tool schema stem %q in %s", stem, dir)
		}
		out[stem] = entry
	}
	return ConfigFromEntries(out), nil
}

// ToolMeta returns metadata for a tool name.
func (c *Config) ToolMeta(name string) (Meta, bool) {
	if c == nil || c.Tools == nil {
		return Meta{}, false
	}
	entry, ok := c.Tools[strings.TrimSpace(name)]
	if !ok {
		return Meta{}, false
	}
	desc := strings.TrimSpace(entry.Description)
	if desc == "" {
		desc = name + " tool"
	}
	schema := entry.Schema
	if schema == nil {
		schema = map[string]any{"type": "object"}
	}
	return Meta{
		Name:               name,
		Description:        desc,
		DescriptionEffects: maps.Clone(entry.DescriptionEffects),
		Tags:               append([]string(nil), entry.Tags...),
		ArgsSchema:         schema,
	}, true
}

// ArgFieldSummary returns required/optional arg names from a JSON schema object.
func ArgFieldSummary(schema map[string]any) (required, optional []string) {
	if schema == nil {
		return nil, nil
	}
	reqSet := map[string]bool{}
	switch raw := schema["required"].(type) {
	case []any:
		for _, item := range raw {
			if s, ok := item.(string); ok {
				reqSet[s] = true
			}
		}
	case []string:
		for _, s := range raw {
			reqSet[s] = true
		}
	}
	props, _ := schema["properties"].(map[string]any)
	if props == nil {
		return nil, nil
	}
	for name := range props {
		if reqSet[name] {
			required = append(required, name)
		} else {
			optional = append(optional, name)
		}
	}
	sort.Strings(required)
	sort.Strings(optional)
	return required, optional
}

// CommandReadOnlyPrunedFields lists top-level command argument fields removed
// when a surface or posture restricts command to read-only native utilities.
func CommandReadOnlyPrunedFields() [6]string {
	return [6]string{
		"capability_request",
		"secret_use",
		"snapshot_capture",
		"socks_proxy",
		"terminal_capture",
		"verification",
	}
}

// ArgFieldPaths returns accepted top-level and nested argument paths.
func ArgFieldPaths(schema map[string]any) []string {
	seen := map[string]bool{}
	collectArgFieldPaths(schema, "", seen, 0)
	out := make([]string, 0, len(seen))
	for path := range seen {
		out = append(out, path)
	}
	sort.Strings(out)
	return out
}

// argFieldDepthMax bounds the walk; tool schemas nest two or three levels.
const argFieldDepthMax = 6

func collectArgFieldPaths(schema map[string]any, prefix string, out map[string]bool, depth int) {
	if schema == nil || depth > argFieldDepthMax {
		return
	}
	if items, ok := schema["items"].(map[string]any); ok {
		collectArgFieldPaths(items, prefix, out, depth+1)
	}
	props, _ := schema["properties"].(map[string]any)
	for name, raw := range props {
		if strings.TrimSpace(name) == "" {
			continue
		}
		path := name
		if prefix != "" {
			path = prefix + "." + name
		}
		out[path] = true
		if child, ok := raw.(map[string]any); ok {
			collectArgFieldPaths(child, path, out, depth+1)
		}
	}
}
