// Package pkgmanifest reads the root-owned manifest a Linux package installs
// beside the host, so the engine can verify the executables it launches against
// the digests the package recorded.
package pkgmanifest

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/dotversion"
	"github.com/lycaon/lycaon/internal/platformfloor"
)

// FormatVersion is the only manifest shape this reader accepts.
const FormatVersion = 2

// DefaultPath is where the package installs the manifest.
const DefaultPath = "/opt/painted-wolf-code/manifest.json"

// MaxManifestBytes bounds a read of the root-owned package manifest. The sealed
// payload inventory includes the bundled Portable Python stdlib/site-packages
// image (~6 MiB pretty-printed), so 16 MiB provides headroom while preserving a
// strict upper bound across producer and installer contracts.
const MaxManifestBytes = 16 << 20

// Manifest records what the package installed.
type Manifest struct {
	FormatVersion int            `json:"format_version"`
	Package       string         `json:"package"`
	Version       string         `json:"version"`
	Architecture  string         `json:"architecture"`
	InstallRoot   string         `json:"install_root"`
	Executables   []Executable   `json:"executables"`
	Payload       []PayloadEntry `json:"payload"`
}

// Executable is one installed file with its recorded digest.
type Executable struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// UnsupportedFormatError reports a manifest written for another reader.
type UnsupportedFormatError struct{ Found int }

func (e *UnsupportedFormatError) Error() string {
	return fmt.Sprintf("native manifest: format_version %d, want %d", e.Found, FormatVersion)
}

// MismatchError reports a file whose content differs from the manifest entry.
type MismatchError struct{ Path, Want, Got string }

func (e *MismatchError) Error() string {
	return fmt.Sprintf("native manifest: %s has sha256 %s, want %s", e.Path, e.Got, e.Want)
}

// UnlistedError reports a path the manifest does not describe.
type UnlistedError struct{ Path string }

func (e *UnlistedError) Error() string {
	return fmt.Sprintf("native manifest: %s is not listed", e.Path)
}

// Load reads and validates the manifest at path.
func Load(path string) (*Manifest, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	m, err := Read(f)
	if err != nil {
		return nil, fmt.Errorf("native manifest %s: %w", path, err)
	}
	return m, nil
}

// Read decodes a bounded manifest from a reader the caller already retained.
// The caller owns the reader's identity, permissions and lifetime.
func Read(reader io.Reader) (*Manifest, error) {
	if reader == nil {
		return nil, errors.New("native manifest: missing reader")
	}
	raw, err := io.ReadAll(io.LimitReader(reader, MaxManifestBytes+1))
	if err != nil {
		return nil, fmt.Errorf("native manifest: read: %w", err)
	}
	if len(raw) > MaxManifestBytes {
		return nil, fmt.Errorf("native manifest: document exceeds %d bytes", MaxManifestBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var m Manifest
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("native manifest: decode: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("native manifest: data after the document")
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return &m, nil
}

// Validate checks every required field against the format contract.
func (m *Manifest) Validate() error {
	if m.FormatVersion != FormatVersion {
		return &UnsupportedFormatError{Found: m.FormatVersion}
	}
	if m.Package == "" {
		return errors.New("native manifest: package is empty")
	}
	if err := validateVersion(m.Version); err != nil {
		return err
	}
	if !slices.Contains(platformfloor.LinuxELFArches(), m.Architecture) {
		return fmt.Errorf("native manifest: architecture %q is not shipped", m.Architecture)
	}
	if !isCleanAbsolute(m.InstallRoot) {
		return fmt.Errorf("native manifest: install_root %q must be absolute and clean", m.InstallRoot)
	}
	if len(m.Executables) == 0 {
		return errors.New("native manifest: executables is empty")
	}
	seen := make(map[string]struct{}, len(m.Executables))
	for _, exe := range m.Executables {
		if !isCleanAbsolute(exe.Path) {
			return fmt.Errorf("native manifest: executable path %q must be absolute and clean", exe.Path)
		}
		if _, dup := seen[exe.Path]; dup {
			return fmt.Errorf("native manifest: executable %q is listed twice", exe.Path)
		}
		seen[exe.Path] = struct{}{}
		if !isLowerHexDigest(exe.SHA256) {
			return fmt.Errorf("native manifest: executable %q sha256 must be 64 lowercase hex characters", exe.Path)
		}
		if exe.Size < 0 {
			return fmt.Errorf("native manifest: executable %q has negative size", exe.Path)
		}
	}
	return m.validatePayload()
}

// validateVersion accepts a dotted numeric core with an optional pre-release suffix.
func validateVersion(v string) error {
	core, _, _ := strings.Cut(v, "-")
	if _, err := dotversion.Compare(core, core); err != nil {
		return fmt.Errorf("native manifest: version %q: %w", v, err)
	}
	return nil
}

func isCleanAbsolute(p string) bool {
	return p != "" && filepath.IsAbs(p) && filepath.Clean(p) == p
}

func isLowerHexDigest(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// Lookup finds the manifest entry for path.
func (m *Manifest) Lookup(path string) (Executable, bool) {
	for _, exe := range m.Executables {
		if exe.Path == path {
			return exe, true
		}
	}
	return Executable{}, false
}
