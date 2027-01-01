package catalog

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/catalogruntime"
	"github.com/lycaon/lycaon/internal/fseffect"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
)

const scannersFileMode = 0o600

// ErrScannerNotFound names a scanner id no catalog layer provides, or a
// missing user overlay row.
var ErrScannerNotFound = errors.New("scanner not found")

// ErrScannerExists is returned when creating a scanner whose id already exists.
var ErrScannerExists = errors.New("scanner already exists")

// CatalogStore applies transactional scanner overlay changes.
type CatalogStore struct {
	moduleRoot string
	homeDir    string
	publish    func() error
}

// NewCatalogStore returns a scanner catalog writer rooted at one device config.
func NewCatalogStore(moduleRoot, homeDir string, publish func() error) *CatalogStore {
	return &CatalogStore{moduleRoot: moduleRoot, homeDir: homeDir, publish: publish}
}

func (s *CatalogStore) update(ctx context.Context, target string, publish bool, apply func() error) error {
	var publishFn func() error
	if publish {
		publishFn = s.publish
	}
	return catalogruntime.UpdateFile(ctx, catalogruntime.FileUpdate{
		LockRoot: s.homeDir,
		Target:   fseffect.PathLocation(target),
		Mode:     scannersFileMode,
		DirMode:  0o700,
		Apply:    apply,
		Publish:  publishFn,
	})
}

// CatalogStoreError is a validation/trust error with a machine code for HTTP mapping.
type CatalogStoreError struct {
	Code    string
	Message string
}

func (e *CatalogStoreError) Error() string {
	if e == nil {
		return ""
	}
	if e.Code == "" {
		return e.Message
	}
	return e.Code + ": " + e.Message
}

func storeErr(code, message string) error {
	return &CatalogStoreError{Code: code, Message: message}
}

// LoadUserScannerOverlay reads a user or project scanners.yaml (missing → empty).
func LoadUserScannerOverlay(path string) (*ScannerConfig, error) {
	cfg, err := loadOptionalScannerConfig(path)
	if err != nil {
		return nil, err
	}
	if cfg == nil {
		return &ScannerConfig{}, nil
	}
	return cfg, nil
}

func saveUserScannerOverlay(path string, cfg *ScannerConfig) error {
	if cfg == nil {
		cfg = &ScannerConfig{}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if len(cfg.Scanners) == 0 {
		if _, err := fseffect.Remove(fseffect.RemoveRequest{Kind: fseffect.RemoveFile, Location: fseffect.PathLocation(path)}); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return err
	}
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.PathLocation(path),
		Source:   bytes.NewReader(data),
		Mode:     scannersFileMode,
		DirMode:  0o700,
	})
	return err
}

func upsertUserScannerRow(cfg *ScannerConfig, entry ScannerEntry) {
	for i, s := range cfg.Scanners {
		if s.ID == entry.ID {
			cfg.Scanners[i] = entry
			return
		}
	}
	cfg.Scanners = append(cfg.Scanners, entry)
}

// SaveDeviceScannerEntry writes a scanner and selects it when enabled.
// Nil preserves an existing state; new rows start disabled.
func (s *CatalogStore) SaveDeviceScannerEntry(ctx context.Context, entry ScannerEntry) error {
	entry.ID = strings.TrimSpace(entry.ID)
	if err := validateUserExternalScanner(s.homeDir, entry); err != nil {
		return err
	}
	slot := PrimaryCategory(entry.Categories)
	if !IsSlotCategory(slot) {
		return storeErr(RejectInvalidEntry, fmt.Sprintf("scanner %q maps to no scanner slot", entry.ID))
	}
	path := UserScannersPath(s.homeDir)
	return s.update(ctx, path, true, func() error {
		overlay, err := LoadUserScannerOverlay(path)
		if err != nil {
			return err
		}
		merged, _, err := LoadMergedScannerCatalog(s.moduleRoot, "", s.homeDir)
		if err != nil {
			return err
		}
		if entry.Enabled == nil {
			enabled := false
			if current, ok := findScannerEntry(merged, entry.ID); ok {
				enabled = current.EnabledOrDefault()
			}
			entry.Enabled = &enabled
		}
		upsertUserScannerRow(overlay, entry)
		if entry.EnabledOrDefault() {
			candidates := append([]ScannerEntry(nil), merged.Scanners...)
			replaced := false
			for i := range candidates {
				if candidates[i].ID == entry.ID {
					candidates[i] = entry
					replaced = true
					break
				}
			}
			if !replaced {
				candidates = append(candidates, entry)
			}
			if err := selectScannerInOverlay(overlay, candidates, slot, entry.ID); err != nil {
				return err
			}
		}
		return saveUserScannerOverlay(path, overlay)
	})
}

// DeleteUserScannerRow removes a user overlay row. Returns ErrScannerNotFound if absent.
func (s *CatalogStore) DeleteUserScannerRow(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	path := UserScannersPath(s.homeDir)
	return s.update(ctx, path, true, func() error {
		cfg, err := LoadUserScannerOverlay(path)
		if err != nil {
			return err
		}
		next := make([]ScannerEntry, 0, len(cfg.Scanners))
		found := false
		for _, row := range cfg.Scanners {
			if row.ID == id {
				found = true
				continue
			}
			next = append(next, row)
		}
		if !found {
			return ErrScannerNotFound
		}
		cfg.Scanners = next
		return saveUserScannerOverlay(path, cfg)
	})
}

func validateProjectDir(projectDir string) (string, error) {
	if strings.TrimSpace(projectDir) == "" || !filepath.IsAbs(projectDir) {
		return "", storeErr(RejectInvalidEntry, "project root path must be an absolute path")
	}
	return projectDir, nil
}

// projectScannerOverlay is a checked project scanners.yaml with the bytes that
// were checked, so a change replaces or removes only those. A missing file has
// nil data.
type projectScannerOverlay struct {
	config *ScannerConfig
	data   []byte
}

func loadProjectScannerOverlay(path string) (projectScannerOverlay, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return projectScannerOverlay{config: &ScannerConfig{}}, nil
	}
	if err != nil {
		return projectScannerOverlay{}, fmt.Errorf("%s: %w", path, err)
	}
	cfg, err := parseStrictProjectEnableOnlyOverlay(data)
	if err != nil {
		return projectScannerOverlay{}, err
	}
	// Ids follow the merged catalog: edge spaces do not count and the first row
	// of an id decides.
	seen := make(map[string]struct{}, len(cfg.Scanners))
	rows := cfg.Scanners[:0]
	for _, row := range cfg.Scanners {
		row.ID = strings.TrimSpace(row.ID)
		if _, repeated := seen[row.ID]; repeated {
			continue
		}
		seen[row.ID] = struct{}{}
		rows = append(rows, row)
	}
	cfg.Scanners = rows
	return projectScannerOverlay{config: cfg, data: append([]byte{}, data...)}, nil
}

// remove deletes the overlay file if it still holds the checked contents.
func (o projectScannerOverlay) remove(path string) error {
	if o.data == nil {
		return nil
	}
	_, err := fseffect.Remove(fseffect.RemoveRequest{
		Kind: fseffect.RemoveFile, Location: fseffect.PathLocation(path),
		BeforeCommit: fseffect.RequireTargetContent(o.data),
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return projectOverlayChanged(err)
}

func projectOverlayChanged(err error) error {
	if errors.Is(err, fseffect.ErrPredicateChanged) || errors.Is(err, fseffect.ErrDestinationExists) {
		return storeErr(RejectInvalidEntry, "project scanners.yaml changed while it was being updated; try again")
	}
	return err
}

// emptyLegacyScannerField accepts the empty fields that earlier releases wrote
// into every project row: categories: [] and a runtime of zeros.
func emptyLegacyScannerField(key string, value *yaml.Node) bool {
	switch key {
	case "categories":
		return value.Kind == yaml.SequenceNode && len(value.Content) == 0
	case "runtime":
		if value.Kind != yaml.MappingNode {
			return false
		}
		for i := 1; i < len(value.Content); i += 2 {
			if value.Content[i].Tag != "!!int" || value.Content[i].Value != "0" {
				return false
			}
		}
		return true
	}
	return false
}

// parseStrictProjectEnableOnlyOverlay inspects raw YAML nodes so zero-valued
// forbidden keys (such as command: [] or engine: ""), blank ids, missing
// enabled flags, unrecognized keys, and malformed/multi-document YAML are all
// refused.
func parseStrictProjectEnableOnlyOverlay(data []byte) (*ScannerConfig, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return &ScannerConfig{}, nil
	}
	var doc yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return &ScannerConfig{}, nil
		}
		return nil, storeErr(RejectProjectFieldsForbidden, fmt.Sprintf("project scanners.yaml has invalid or unrecognized contents: %v", err))
	}
	var trailing yaml.Node
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, storeErr(RejectProjectFieldsForbidden, "project scanners.yaml may only contain a single enablement document")
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return &ScannerConfig{}, nil
	}
	root := doc.Content[0]
	if root.Kind == yaml.ScalarNode && root.Tag == "!!null" {
		return &ScannerConfig{}, nil
	}
	if root.Kind != yaml.MappingNode {
		return nil, storeErr(RejectProjectFieldsForbidden, "project scanners.yaml must be a mapping containing only scanners")
	}
	sawScanners := false
	for i := 0; i+1 < len(root.Content); i += 2 {
		keyNode, valNode := root.Content[i], root.Content[i+1]
		if keyNode.Kind != yaml.ScalarNode || keyNode.Value != "scanners" {
			return nil, storeErr(RejectProjectFieldsForbidden, fmt.Sprintf("project scanners.yaml contains unrecognized top-level key %q", keyNode.Value))
		}
		if sawScanners {
			return nil, storeErr(RejectProjectFieldsForbidden, "project scanners.yaml contains duplicate scanners key")
		}
		sawScanners = true
		if valNode.Kind == yaml.ScalarNode && valNode.Tag == "!!null" {
			continue
		}
		if valNode.Kind != yaml.SequenceNode {
			return nil, storeErr(RejectProjectFieldsForbidden, "project scanners.yaml scanners must be a sequence")
		}
		for _, rowNode := range valNode.Content {
			if rowNode.Kind != yaml.MappingNode {
				return nil, storeErr(RejectProjectFieldsForbidden, "project scanners.yaml rows must be mappings")
			}
			var hasID, hasEnabled bool
			for j := 0; j+1 < len(rowNode.Content); j += 2 {
				rk, rv := rowNode.Content[j], rowNode.Content[j+1]
				if rk.Kind != yaml.ScalarNode {
					return nil, storeErr(RejectProjectFieldsForbidden, "project scanners.yaml row keys must be strings")
				}
				switch rk.Value {
				case "id":
					if hasID || rv.Kind != yaml.ScalarNode || rv.Tag != "!!str" || strings.TrimSpace(rv.Value) == "" {
						return nil, storeErr(RejectProjectFieldsForbidden, "project scanners.yaml row id must be a nonblank string")
					}
					hasID = true
				case "enabled":
					if hasEnabled || rv.Kind != yaml.ScalarNode || rv.Tag != "!!bool" {
						return nil, storeErr(RejectProjectFieldsForbidden, "project scanners.yaml row enabled must be a boolean")
					}
					hasEnabled = true
				default:
					if !emptyLegacyScannerField(rk.Value, rv) {
						return nil, storeErr(RejectProjectFieldsForbidden, fmt.Sprintf("project scanners.yaml may only set id and enabled (found %q)", rk.Value))
					}
				}
			}
			if !hasID || !hasEnabled {
				return nil, storeErr(RejectProjectFieldsForbidden, "project scanners.yaml rows must set both id and enabled")
			}
		}
	}
	var cfg ScannerConfig
	strictDec := yaml.NewDecoder(bytes.NewReader(data))
	strictDec.KnownFields(true)
	if err := strictDec.Decode(&cfg); err != nil {
		return nil, storeErr(RejectProjectFieldsForbidden, fmt.Sprintf("project scanners.yaml has invalid or unrecognized contents: %v", err))
	}
	for _, row := range cfg.Scanners {
		if !isEnableOnlyRow(row) {
			return nil, storeErr(RejectProjectFieldsForbidden, "project scanners.yaml may only set id and enabled")
		}
	}
	return &cfg, nil
}

type projectScannerOverlayFile struct {
	Scanners []projectScannerOverlayRow `yaml:"scanners"`
}

type projectScannerOverlayRow struct {
	ID      string `yaml:"id"`
	Enabled *bool  `yaml:"enabled"`
}

// save writes config over the checked contents.
func (o projectScannerOverlay) save(path string) error {
	cfg := o.config
	if len(cfg.Scanners) == 0 {
		return o.remove(path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	out := projectScannerOverlayFile{
		Scanners: make([]projectScannerOverlayRow, 0, len(cfg.Scanners)),
	}
	for _, row := range cfg.Scanners {
		out.Scanners = append(out.Scanners, projectScannerOverlayRow{
			ID:      row.ID,
			Enabled: row.Enabled,
		})
	}
	data, err := yaml.Marshal(out)
	if err != nil {
		return err
	}
	req := fseffect.ReplaceRequest{
		Location:  fseffect.PathLocation(path),
		Source:    bytes.NewReader(data),
		Mode:      scannersFileMode,
		DirMode:   0o700,
		NoReplace: o.data == nil,
	}
	if o.data != nil {
		unchanged := fseffect.RequireTargetContent(o.data)
		req.BeforeCommit = func(target fseffect.Target, _ fseffect.Result) error { return unchanged(target) }
	}
	_, err = fseffect.Replace(req)
	return projectOverlayChanged(err)
}

// SetProjectScannerEnabled writes project enable-only overlay for a known scanner id.
func (s *CatalogStore) SetProjectScannerEnabled(ctx context.Context, projectDir, id string, enabled bool) error {
	dir, err := validateProjectDir(projectDir)
	if err != nil {
		return err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return storeErr(RejectInvalidEntry, "scanner id required")
	}
	path := ProjectScannersPath(dir)
	return s.update(ctx, path, false, func() error {
		merged, _, err := LoadMergedScannerCatalog(s.moduleRoot, "", s.homeDir)
		if err != nil {
			return err
		}
		chosen, known := findScannerEntry(merged, id)
		if !known {
			return fmt.Errorf("%w: %q", ErrScannerNotFound, id)
		}
		overlay, err := loadProjectScannerOverlay(path)
		if err != nil {
			return err
		}
		cfg := overlay.config
		if enabled {
			slot := PrimaryCategory(chosen.Categories)
			for _, scanner := range merged.Scanners {
				if PrimaryCategory(scanner.Categories) != slot {
					continue
				}
				if err := setScannerEnabledInOverlay(cfg, scanner.ID, scanner.ID == id, true); err != nil {
					return err
				}
			}
		} else if err := setScannerEnabledInOverlay(cfg, id, false, true); err != nil {
			return err
		}
		return overlay.save(path)
	})
}

// ClearProjectScannerOverrides atomically removes an enablement-only project
// scanners.yaml overlay so the project inherits device scanner enablement.
// Refuses empty/relative project roots and refuses to discard invalid,
// unrecognized, or non-enablement overlay contents. Unrelated files in the
// project overlay directory and device overlays are untouched.
func (s *CatalogStore) ClearProjectScannerOverrides(ctx context.Context, projectDir string) error {
	dir, err := validateProjectDir(projectDir)
	if err != nil {
		return err
	}
	path := ProjectScannersPath(dir)
	return s.update(ctx, path, false, func() error {
		overlay, err := loadProjectScannerOverlay(path)
		if err != nil {
			return err
		}
		return overlay.remove(path)
	})
}

// setScannerEnabledInOverlay updates an in-memory overlay so callers can
// persist a complete slot swap with one file replacement.
func setScannerEnabledInOverlay(cfg *ScannerConfig, id string, enabled, projectOnly bool) error {
	value := enabled
	for i, row := range cfg.Scanners {
		if row.ID != id {
			continue
		}
		if projectOnly && !isEnableOnlyRow(row) {
			return storeErr(RejectProjectFieldsForbidden, "project scanners.yaml may only set id and enabled")
		}
		if projectOnly || isEnableOnlyRow(row) {
			cfg.Scanners[i] = ScannerEntry{ID: id, Enabled: &value}
		} else {
			row.Enabled = &value
			cfg.Scanners[i] = row
		}
		return nil
	}
	cfg.Scanners = append(cfg.Scanners, ScannerEntry{ID: id, Enabled: &value})
	return nil
}

// CreateUserExternalScanner validates and persists a new user external scanner.
func (s *CatalogStore) CreateUserExternalScanner(ctx context.Context, entry ScannerEntry) error {
	id := strings.TrimSpace(entry.ID)
	if id == "" {
		return storeErr(RejectInvalidEntry, "scanner id required")
	}
	entry.ID = id
	entry.Driver = DriverExternal
	entry.Impl = ""
	off := false
	entry.Enabled = &off

	host, err := LoadScannerConfig()
	if err != nil {
		return err
	}
	for _, s := range host.Scanners {
		if s.ID == id {
			return storeErr(RejectInvalidEntry, fmt.Sprintf("scanner id %q is host stock; use PUT to overlay", id))
		}
	}

	if err := validateUserExternalScanner(s.homeDir, entry); err != nil {
		return err
	}
	path := UserScannersPath(s.homeDir)
	return s.update(ctx, path, true, func() error {
		existing, err := LoadUserScannerOverlay(path)
		if err != nil {
			return err
		}
		for _, row := range existing.Scanners {
			if row.ID == id {
				return ErrScannerExists
			}
		}
		upsertUserScannerRow(existing, entry)
		return saveUserScannerOverlay(path, existing)
	})
}

func validateUserExternalScanner(homeDir string, entry ScannerEntry) error {
	if entry.Driver != DriverExternal || strings.TrimSpace(entry.Impl) != "" {
		return storeErr(RejectCommunityDriverForbidden, "user scanner definitions must use the external driver")
	}
	if err := validateScannerEntry(entry); err != nil {
		return storeErr(RejectInvalidEntry, err.Error())
	}
	if !scanoutput.IsUserExternalParserAllowed(strings.TrimSpace(entry.OutputParser)) {
		return storeErr(RejectCommunityParserForbidden,
			fmt.Sprintf("output_parser %q not allowed for user external scanners", entry.OutputParser))
	}
	if err := ValidateExternalArgv(entry.Command, nil); err != nil {
		return storeErr(catalogErrorCode(err), catalogErrorDetail(err))
	}
	if strings.TrimSpace(entry.OutputParser) == scanoutput.OutputParserMapJSON {
		if _, err := scanoutput.LoadMapper(homeDir, strings.TrimSpace(entry.MapperID)); err != nil {
			return storeErr(RejectMapperMissing, err.Error())
		}
	}
	return nil
}

// CommandSummary joins argv without expanding placeholders or including env values.
func CommandSummary(command []string) string {
	if len(command) == 0 {
		return ""
	}
	return strings.Join(command, " ")
}

// RequiresBinaryLabel returns a display hint for the external binary (basename of argv0).
func RequiresBinaryLabel(command []string) string {
	if len(command) == 0 {
		return ""
	}
	return filepath.Base(strings.TrimSpace(command[0]))
}

// CheckIssueCodes projects typed check diagnostics to wire codes.
func CheckIssueCodes(report ScannerCheckReport) []string {
	out := make([]string, 0, len(report.Issues))
	for _, issue := range report.Issues {
		if issue.Code == ScannerDiagnosticDisabled {
			// Not a trust rejection; omit from closed issue codes.
			continue
		}
		if issue.Code != "" {
			out = append(out, issue.Code)
		}
	}
	return out
}
