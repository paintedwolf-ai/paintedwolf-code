// Package pythoncatalog defines the Portable Python image manifest contract,
// launch package catalog, read-only pip inventory formatting, diagnostics,
// direct tool argument validation, and CLI parsing/routing rules.
package pythoncatalog

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
)

// ImageManifestSchemaVersion identifies the shared PY01/PY02 image manifest JSON contract.
const ImageManifestSchemaVersion = "portable-python.image-manifest/v1"

// ImageManifest is the machine-readable inventory of a built Portable Python image.
// PY02 produces it from the actual built WASI CPython image; PY01 and host tools consume it
// for discovery, read-only pip inventory, CLI dispatch, and diagnostics.
type ImageManifest struct {
	SchemaVersion      string               `json:"schema_version"`
	ImageID            string               `json:"image_id"`
	BuiltAt            string               `json:"built_at"`
	Target             string               `json:"target"`
	Interpreter        InterpreterInfo      `json:"interpreter"`
	PackagesRoot       string               `json:"packages_root"`
	Distributions      []DistributionRecord `json:"distributions"`
	BundledFonts       []BundledFontRecord  `json:"bundled_fonts,omitempty"`
	NoticesPath        string               `json:"notices_path,omitempty"`
	StdlibCapabilities []string             `json:"stdlib_capabilities"`
	WasmImports        []WasmImportRecord   `json:"wasm_imports"`
}

// BundledFontRecord describes a pinned redistributable font asset in the image.
type BundledFontRecord struct {
	Family      string `json:"family"`
	Style       string `json:"style"`
	ImagePath   string `json:"image_path"`
	GuestPath   string `json:"guest_path"`
	SHA256      string `json:"sha256"`
	License     string `json:"license"`
	LicensePath string `json:"license_path,omitempty"`
	SourceURL   string `json:"source_url,omitempty"`
}

// InterpreterInfo identifies the pinned CPython WASI interpreter and build inputs.
type InterpreterInfo struct {
	Name         string            `json:"name"`
	Version      string            `json:"version"`
	WasmPath     string            `json:"wasm_path"`
	WasmSHA256   string            `json:"wasm_sha256"`
	StdlibPath   string            `json:"stdlib_path"`
	StdlibSHA256 string            `json:"stdlib_sha256"`
	BuildInputs  map[string]string `json:"build_inputs,omitempty"`
	Patches      []PatchSpec       `json:"patches,omitempty"`
}

// PatchSpec records one applied patch in the built image.
type PatchSpec struct {
	Target string `json:"target"`
	Reason string `json:"reason"`
}

// DistributionRecord describes one installed Python distribution in the immutable image.
type DistributionRecord struct {
	Name           string   `json:"name"`
	NormalizedName string   `json:"normalized_name"`
	Version        string   `json:"version"`
	Public         bool     `json:"public"`
	Imports        []string `json:"imports"`
	Backend        string   `json:"backend,omitempty"`
	Features       []string `json:"features,omitempty"`
	ConsoleScripts []string `json:"console_scripts"`
	HasPackageData bool     `json:"has_package_data"`
	DistInfoPath   string   `json:"dist_info_path"`
	License        string   `json:"license"`
	SourceURL      string   `json:"source_url"`
	SourceSHA256   string   `json:"source_sha256"`
	TreeSHA256     string   `json:"tree_sha256"`
}

// WasmImportRecord inventories one host import required by the WASI Python binary.
type WasmImportRecord struct {
	Module      string `json:"module"`
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Disposition string `json:"disposition"`
	Authority   string `json:"authority"`
	FailureMode string `json:"failure_mode,omitempty"`
}

var pep503Separator = regexp.MustCompile(`[-_.]+`)

// NormalizeDistributionName normalizes a Python distribution name per PEP 503.
func NormalizeDistributionName(name string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return ""
	}
	return strings.ToLower(pep503Separator.ReplaceAllString(trimmed, "-"))
}

// LoadImageManifest reads, decodes, and validates an ImageManifest JSON file from disk.
func LoadImageManifest(path string) (ImageManifest, error) {
	// #nosec G304 -- path is an explicit caller-provided manifest file path.
	data, err := os.ReadFile(path)
	if err != nil {
		return ImageManifest{}, fmt.Errorf("read image manifest %q: %w", path, err)
	}
	return ParseImageManifest(data)
}

// ParseImageManifest decodes and validates an ImageManifest JSON document.
func ParseImageManifest(data []byte) (ImageManifest, error) {
	var manifest ImageManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return ImageManifest{}, fmt.Errorf("decode image manifest: %w", err)
	}
	if err := manifest.Validate(); err != nil {
		return ImageManifest{}, err
	}
	return manifest, nil
}

// Validate checks structural completeness and uniqueness invariants on the manifest.
func (m ImageManifest) Validate() error {
	if m.SchemaVersion != ImageManifestSchemaVersion {
		return fmt.Errorf("unsupported image manifest schema_version %q (want %q)", m.SchemaVersion, ImageManifestSchemaVersion)
	}
	if strings.TrimSpace(m.ImageID) == "" {
		return fmt.Errorf("image manifest missing image_id")
	}
	if strings.TrimSpace(m.BuiltAt) == "" {
		return fmt.Errorf("image manifest missing built_at")
	}
	if strings.TrimSpace(m.Target) == "" {
		return fmt.Errorf("image manifest missing target")
	}
	if strings.TrimSpace(m.Interpreter.Name) == "" || strings.TrimSpace(m.Interpreter.Version) == "" {
		return fmt.Errorf("image manifest missing interpreter name or version")
	}
	if strings.TrimSpace(m.PackagesRoot) == "" {
		return fmt.Errorf("image manifest missing packages_root")
	}
	if err := validateDistributions(m.Distributions); err != nil {
		return err
	}
	if err := validateStdlibCapabilities(m.StdlibCapabilities); err != nil {
		return err
	}
	for _, imp := range m.WasmImports {
		if strings.TrimSpace(imp.Module) == "" || strings.TrimSpace(imp.Name) == "" {
			return fmt.Errorf("image manifest wasm_imports entry missing module or name")
		}
	}
	return nil
}

func validateDistributions(dists []DistributionRecord) error {
	if len(dists) == 0 {
		return fmt.Errorf("image manifest has no distributions")
	}
	seenDist := make(map[string]bool, len(dists))
	seenCLI := map[string]bool{}
	for _, d := range dists {
		if strings.TrimSpace(d.Name) == "" || strings.TrimSpace(d.Version) == "" {
			return fmt.Errorf("distribution missing name or version")
		}
		norm := NormalizeDistributionName(d.Name)
		if d.NormalizedName != norm {
			return fmt.Errorf("distribution %q normalized_name %q != %q", d.Name, d.NormalizedName, norm)
		}
		if seenDist[norm] {
			return fmt.Errorf("duplicate distribution %q", norm)
		}
		seenDist[norm] = true
		if len(d.Imports) == 0 {
			return fmt.Errorf("distribution %q has no imports", d.Name)
		}
		if strings.TrimSpace(d.DistInfoPath) == "" {
			return fmt.Errorf("distribution %q missing dist_info_path", d.Name)
		}
		for _, script := range d.ConsoleScripts {
			name := strings.TrimSpace(script)
			if name == "" {
				return fmt.Errorf("distribution %q has empty console script", d.Name)
			}
			if seenCLI[name] {
				return fmt.Errorf("duplicate console script %q", name)
			}
			seenCLI[name] = true
		}
	}
	return nil
}

func validateStdlibCapabilities(caps []string) error {
	seen := make(map[string]bool, len(caps))
	for _, c := range caps {
		trimmed := strings.TrimSpace(c)
		if trimmed == "" {
			return fmt.Errorf("empty stdlib capability entry")
		}
		if seen[trimmed] {
			return fmt.Errorf("duplicate stdlib capability %q", trimmed)
		}
		seen[trimmed] = true
	}
	return nil
}

// FindDistribution looks up a distribution by PEP 503 normalized name.
func (m ImageManifest) FindDistribution(name string) (DistributionRecord, bool) {
	norm := NormalizeDistributionName(name)
	if norm == "" {
		return DistributionRecord{}, false
	}
	for _, d := range m.Distributions {
		if d.NormalizedName == norm {
			return d, true
		}
	}
	return DistributionRecord{}, false
}

// FindByImport looks up the distribution providing the exact Python import name.
func (m ImageManifest) FindByImport(importName string) (DistributionRecord, bool) {
	trimmed := strings.TrimSpace(importName)
	if trimmed == "" {
		return DistributionRecord{}, false
	}
	for _, d := range m.Distributions {
		if slices.Contains(d.Imports, trimmed) {
			return d, true
		}
	}
	return DistributionRecord{}, false
}

// FindConsoleScript looks up an advertised console script by command name.
func (m ImageManifest) FindConsoleScript(cliName string) (DistributionRecord, string, bool) {
	trimmed := strings.TrimSpace(cliName)
	if trimmed == "" {
		return DistributionRecord{}, "", false
	}
	for _, d := range m.Distributions {
		if slices.Contains(d.ConsoleScripts, trimmed) {
			return d, trimmed, true
		}
	}
	return DistributionRecord{}, "", false
}

// PublicDistributions returns the distributions marked public in manifest order.
func (m ImageManifest) PublicDistributions() []DistributionRecord {
	out := make([]DistributionRecord, 0, len(m.Distributions))
	for _, d := range m.Distributions {
		if d.Public {
			out = append(out, d)
		}
	}
	return out
}

// PublicImportNames returns the sorted, deduplicated public Python import names
// from the validated manifest. Dotted names are preserved and private names
// (any segment starting with "_") are omitted. Always returns a non-nil slice
// so a present manifest with zero public imports is distinct from unavailable.
func (m ImageManifest) PublicImportNames() []string {
	seen := make(map[string]struct{})
	out := make([]string, 0)
	for _, d := range m.PublicDistributions() {
		for _, raw := range d.Imports {
			name := strings.TrimSpace(raw)
			if name == "" || isPrivatePythonImport(name) {
				continue
			}
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

func isPrivatePythonImport(name string) bool {
	for _, seg := range strings.Split(name, ".") {
		if seg == "" || strings.HasPrefix(seg, "_") {
			return true
		}
	}
	return false
}

// AdvertisedConsoleScripts returns every exposed console script in manifest order.
func (m ImageManifest) AdvertisedConsoleScripts() []string {
	var out []string
	for _, d := range m.Distributions {
		out = append(out, d.ConsoleScripts...)
	}
	return out
}
