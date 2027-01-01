package mcp

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
)

const mcpFileMode = 0o600

// UserMCPConfig is the on-disk shape for ~/.config/paintedwolf/mcp.yaml and <overlay>/mcp.yaml.
type UserMCPConfig struct {
	Providers []MCPProviderOverlay `yaml:"providers"`
}

// OverlayUnknownFieldError identifies a key outside the closed mcp.yaml shape.
type OverlayUnknownFieldError struct {
	Field string
}

func (e *OverlayUnknownFieldError) Error() string {
	return fmt.Sprintf("mcp overlay: unknown field %q", e.Field)
}

// IsOverlayUnknownFieldError reports whether an overlay contains an unknown key.
func IsOverlayUnknownFieldError(err error) bool {
	var target *OverlayUnknownFieldError
	return errors.As(err, &target)
}

func projectMCPPath(projectDir string) string {
	return settingsoverlay.ProjectOverlayPath(projectDir, settingsoverlay.BasenameMCP)
}

// LoadUserMCPConfig reads the device MCP overlay.
// Missing file or empty path → empty config. Duplicate ids → DuplicateIDError.
func LoadUserMCPConfig(path string) (*UserMCPConfig, error) {
	if strings.TrimSpace(path) == "" {
		return &UserMCPConfig{}, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &UserMCPConfig{}, nil
		}
		return nil, err
	}
	return parseUserMCPConfig(data)
}

// loadOverlay is called with the catalog lock held.
func loadOverlay(loc fseffect.Location) (*UserMCPConfig, error) {
	data, err := fseffect.ReadRegular(loc)
	if errors.Is(err, os.ErrNotExist) {
		return &UserMCPConfig{}, nil
	}
	if err != nil {
		return nil, err
	}
	return parseUserMCPConfig(data)
}

func parseUserMCPConfig(data []byte) (*UserMCPConfig, error) {
	if err := validateOverlayFields(data); err != nil {
		return nil, err
	}
	var cfg UserMCPConfig
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return nil, err
	}
	if err := duplicateOverlayIDs(cfg.Providers); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func validateOverlayFields(data []byte) error {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return err
	}
	if len(doc.Content) == 0 {
		return nil
	}
	root := dereferenceYAMLNode(doc.Content[0])
	if root == nil || root.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		key := root.Content[i].Value
		if key != "providers" {
			return &OverlayUnknownFieldError{Field: key}
		}
		providers := dereferenceYAMLNode(root.Content[i+1])
		if providers == nil || providers.Kind != yaml.SequenceNode {
			continue
		}
		for _, provider := range providers.Content {
			if err := validateProviderOverlayFields(provider); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateProviderOverlayFields(node *yaml.Node) error {
	node = dereferenceYAMLNode(node)
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	allowed := map[string]struct{}{
		"id": {}, "url": {}, "command": {}, "args": {}, "env": {},
		"headers": {}, "token": {}, "version": {}, "enabled": {},
		"recipe": {}, "credential_wire": {}, "credential_header": {},
		"tool_loading": {},
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := node.Content[i].Value
		if _, ok := allowed[key]; !ok {
			return &OverlayUnknownFieldError{Field: key}
		}
	}
	return nil
}

func dereferenceYAMLNode(node *yaml.Node) *yaml.Node {
	for node != nil && node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	return node
}

func saveUserMCPConfig(path fseffect.Location, cfg UserMCPConfig) error {
	if filepath.Base(path.Rel) == path.Rel {
		if err := os.MkdirAll(path.Root, 0o700); err != nil {
			return err
		}
	}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return err
	}
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location: path,
		Source:   bytes.NewReader(data),
		Mode:     mcpFileMode,
		DirMode:  0o700,
	})
	return err
}

// ProfilesForProvider returns profile names referencing providerID.
func ProfilesForProvider(distro *DistroMCPConfig, providerID string) []string {
	if distro == nil {
		return nil
	}
	var out []string
	for name, ref := range distro.Profiles {
		for _, id := range ref.Providers {
			if id == providerID {
				out = append(out, name)
				break
			}
		}
	}
	sort.Strings(out)
	return out
}

func setProviderEnabled(path fseffect.Location, providerID string, enabled bool) error {
	return patchProviderOverlay(path, providerID, func(ov *MCPProviderOverlay) {
		e := enabled
		ov.Enabled = &e
	})
}

func patchProviderOverlay(path fseffect.Location, providerID string, mut func(*MCPProviderOverlay)) error {
	cfg, err := loadOverlay(path)
	if err != nil {
		return err
	}
	found := false
	for i, s := range cfg.Providers {
		if s.ID == providerID {
			ov := s
			mut(&ov)
			cfg.Providers[i] = ov
			found = true
			break
		}
	}
	if !found {
		ov := MCPProviderOverlay{ID: providerID}
		mut(&ov)
		cfg.Providers = append(cfg.Providers, ov)
	}
	return saveUserMCPConfig(path, *cfg)
}

func findProviderOverlayRow(cfg *UserMCPConfig, providerID string) (MCPProviderOverlay, bool) {
	if cfg == nil {
		return MCPProviderOverlay{}, false
	}
	for _, s := range cfg.Providers {
		if s.ID == providerID {
			return cloneProviderOverlay(s), true
		}
	}
	return MCPProviderOverlay{}, false
}

func upsertProviderOverlayRow(cfg *UserMCPConfig, ov MCPProviderOverlay) {
	for i, s := range cfg.Providers {
		if s.ID == ov.ID {
			cfg.Providers[i] = ov
			return
		}
	}
	cfg.Providers = append(cfg.Providers, ov)
}

func removeProviderOverlayRow(cfg *UserMCPConfig, providerID string) {
	next := make([]MCPProviderOverlay, 0, len(cfg.Providers))
	for _, s := range cfg.Providers {
		if s.ID == providerID {
			continue
		}
		next = append(next, s)
	}
	cfg.Providers = next
}

func writeOrRemoveUserMCPConfig(path fseffect.Location, cfg UserMCPConfig) error {
	if len(cfg.Providers) == 0 {
		if _, err := fseffect.Remove(fseffect.RemoveRequest{Kind: fseffect.RemoveFile, Location: path}); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	return saveUserMCPConfig(path, cfg)
}

// OverrideIDs returns provider ids present in an overlay file.
func OverrideIDs(cfg *UserMCPConfig) map[string]struct{} {
	out := map[string]struct{}{}
	if cfg == nil {
		return out
	}
	for _, s := range cfg.Providers {
		if s.ID == "" {
			continue
		}
		out[s.ID] = struct{}{}
	}
	return out
}

// ErrUnknownMCPProvider is returned when enable/inherit targets a missing catalog id.
func ErrUnknownMCPProvider(id string) error {
	return AdminErrID(CodeProviderNotFound, id)
}
