package settingsoverlay

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

const MaxFormat = 3
const FormatFileName = "overlay.yaml"

type formatDocument struct {
	OverlayFormat yaml.Node `yaml:"overlay_format"`
}

// FormatPath returns the overlay format path for root.
func FormatPath(root string) string {
	root = strings.TrimSpace(root)
	if root == "" {
		return ""
	}
	return filepath.Join(Dir(filepath.Clean(root)), FormatFileName)
}

// ReadFormat returns the format for root.
func ReadFormat(root string) (int, error) {
	format, _, err := readFormatState(root)
	return format, err
}

func readFormatState(root string) (format int, exists bool, err error) {
	root = strings.TrimSpace(root)
	if root == "" {
		return MaxFormat, true, nil
	}
	path := FormatPath(root)
	data, exists, err := readFormatFile(path)
	if err != nil {
		return 0, false, attachMinimum(root, err)
	}
	if !exists {
		return 1, false, nil
	}
	format, err = parseFormat(path, data)
	if err != nil {
		return 0, true, attachMinimum(root, err)
	}
	return format, true, nil
}

func readFormatFile(path string) (data []byte, exists bool, err error) {
	data, err = os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		info, lstatErr := os.Lstat(path)
		if lstatErr == nil && info.Mode()&os.ModeSymlink != 0 {
			target, _ := os.Readlink(path)
			return nil, true, &FormatError{Path: path, Target: target, Fault: FormatFaultBrokenLink, Minimum: 1, Cause: err}
		}
		if lstatErr != nil && !errors.Is(lstatErr, os.ErrNotExist) {
			var located *os.PathError
			if errors.As(lstatErr, &located) {
				lstatErr = located.Err
			}
			return nil, false, &FormatError{Path: path, Fault: FormatFaultUnreadable, Minimum: 1, Cause: lstatErr}
		}
		return nil, false, nil
	}
	if err != nil {
		var located *os.PathError
		if errors.As(err, &located) {
			err = located.Err
		}
		return nil, false, &FormatError{Path: path, Fault: FormatFaultUnreadable, Minimum: 1, Cause: err}
	}
	return data, true, nil
}

func parseFormat(path string, data []byte) (int, error) {
	refuse := func(fault FormatFault, found int, cause error) (int, error) {
		return 0, &FormatError{Path: path, Fault: fault, Found: found, Minimum: 1, Cause: cause}
	}
	var root yaml.Node
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&root); errors.Is(err, io.EOF) {
		return refuse(FormatFaultMissing, 0, nil)
	} else if err != nil {
		return refuse(FormatFaultNotYAML, 0, err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err == nil {
		return refuse(FormatFaultSeveralDocuments, 0, nil)
	} else if !errors.Is(err, io.EOF) {
		return refuse(FormatFaultNotYAML, 0, err)
	}
	if root.Content[0].Kind != yaml.MappingNode {
		return refuse(FormatFaultMissing, 0, nil)
	}
	var doc formatDocument
	if err := root.Decode(&doc); err != nil {
		return refuse(FormatFaultNotYAML, 0, err)
	}
	if doc.OverlayFormat.IsZero() {
		return refuse(FormatFaultMissing, 0, nil)
	}
	if doc.OverlayFormat.Kind == yaml.ScalarNode && doc.OverlayFormat.ShortTag() == "!!null" {
		return refuse(FormatFaultMissing, 0, nil)
	}
	if doc.OverlayFormat.Kind != yaml.ScalarNode || doc.OverlayFormat.ShortTag() != "!!int" {
		return refuse(FormatFaultNotWholeNumber, 0, nil)
	}
	var format int
	if err := doc.OverlayFormat.Decode(&format); err != nil {
		return refuse(FormatFaultNotWholeNumber, 0, nil)
	}
	if format < 1 {
		return refuse(FormatFaultNotPositive, format, nil)
	}
	return format, nil
}

// CheckFormat validates one overlay format.
func CheckFormat(root string) error {
	root = strings.TrimSpace(root)
	format, exists, err := readFormatState(root)
	if err != nil {
		return err
	}
	if format > MaxFormat {
		return attachMinimum(root, &FormatError{Path: FormatPath(root), Fault: FormatFaultTooNew, Found: format})
	}
	if root == "" {
		return nil
	}
	minimum, artifact, err := requiredFormat(root)
	if err != nil {
		return err
	}
	if !exists && minimum > 1 {
		return &FormatError{Path: FormatPath(root), Fault: FormatFaultFileMissing, Minimum: minimum, Artifact: artifact}
	}
	if exists && format < minimum {
		return &FormatError{Path: FormatPath(root), Fault: FormatFaultTooOldForArtifact, Found: format, Minimum: minimum, Artifact: artifact}
	}
	return nil
}

// requiredFormat inspects the project's overlay files from formatMinimums.
// It returns the highest minimum required by any present artifact (at least 1)
// and the artifact that requires it.
func requiredFormat(root string) (minimum int, artifact string, err error) {
	minimum = 1
	root = strings.TrimSpace(root)
	if root == "" {
		return minimum, "", nil
	}
	for _, name := range slices.Sorted(maps.Keys(formatMinimums)) {
		if _, statErr := os.Lstat(filepath.Join(Dir(root), name)); statErr == nil {
			if req := formatMinimums[name]; req > minimum {
				minimum = req
				artifact = Rel(name)
			}
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return 0, "", fmt.Errorf("inspect overlay artifact %s: %w", name, statErr)
		}
	}
	return minimum, artifact, nil
}

// attachMinimum populates FormatError.Minimum from the project's files.
// When the project's files cannot be inspected, Minimum is cleared to 0 so no
// minimum is claimed.
func attachMinimum(root string, err error) error {
	var formatErr *FormatError
	if !errors.As(err, &formatErr) {
		return err
	}
	minimum, _, minErr := requiredFormat(root)
	if minErr != nil {
		formatErr.Minimum = 0
		return err
	}
	formatErr.Minimum = minimum
	return err
}

// formatMinimums are the overlay files that require at least an overlay
// format when present.
var formatMinimums = map[string]int{BasenameIgnores: 3}

// CheckFormats validates resolved overlay roots.
func CheckFormats(paths []string) error {
	for _, path := range paths {
		if path = strings.TrimSpace(path); path != "" {
			if err := CheckFormat(path); err != nil {
				return err
			}
		}
	}
	return nil
}
