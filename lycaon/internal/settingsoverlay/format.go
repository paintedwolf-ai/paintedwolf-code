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
	root = strings.TrimSpace(root)
	if root == "" {
		return MaxFormat, nil
	}
	path := FormatPath(root)
	data, exists, err := readFormatFile(path)
	if err != nil {
		return 0, err
	}
	if !exists {
		return 1, nil
	}
	return parseFormat(path, data)
}

func readFormatFile(path string) (data []byte, exists bool, err error) {
	data, err = os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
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
	var format *int
	if err := doc.OverlayFormat.Decode(&format); err != nil {
		return refuse(FormatFaultNotWholeNumber, 0, nil)
	}
	if format == nil {
		return refuse(FormatFaultMissing, 0, nil)
	}
	if *format < 1 {
		return refuse(FormatFaultNotPositive, *format, nil)
	}
	return *format, nil
}

// CheckFormat validates one overlay format.
func CheckFormat(root string) error {
	root = strings.TrimSpace(root)
	format, err := ReadFormat(root)
	if err != nil {
		return err
	}
	if format > MaxFormat {
		return &FormatError{Path: FormatPath(root), Fault: FormatFaultTooNew, Found: format, Minimum: 1}
	}
	if root == "" {
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(formatMinimums)) {
		if _, err := os.Lstat(filepath.Join(Dir(root), name)); err == nil {
			if minimum := formatMinimums[name]; format < minimum {
				return &FormatError{Path: FormatPath(root), Fault: FormatFaultTooOldForArtifact, Found: format, Minimum: minimum, Artifact: Rel(name)}
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect overlay artifact %s: %w", name, err)
		}
	}
	return nil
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
