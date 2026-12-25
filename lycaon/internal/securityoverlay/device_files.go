package securityoverlay

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
)

// DeviceList names a list of protections a person may extend, by its file or
// folder in the configuration directory.
type DeviceList string

const (
	// SensitiveLocations is a folder of files that add locations to ask about.
	SensitiveLocations DeviceList = "ask-triggers"
	// HighRiskDestinations adds destinations that raise the risk of an ask.
	HighRiskDestinations DeviceList = "consequence-band.yaml"
	// ActionSemantics maps more tool actions for detection rules.
	ActionSemantics DeviceList = "detection-action-semantics.yaml"
)

// DeviceLists returns every list DeviceFiles reads.
func DeviceLists() []DeviceList {
	return []DeviceList{SensitiveLocations, HighRiskDestinations, ActionSemantics}
}

// EntryError is a refused entry and where it stands in its file.
type EntryError struct {
	// At is the way to the entry: mapping keys and sequence indexes.
	At  []any
	Err error
}

func (e *EntryError) Error() string { return e.Err.Error() }
func (e *EntryError) Unwrap() error { return e.Err }

// AtCollision adds to a CollisionError where the entry stands in list.
func AtCollision(err error, list string) error {
	var collision *CollisionError
	if !errors.As(err, &collision) {
		return err
	}
	return &EntryError{At: []any{list, collision.Index}, Err: err}
}

// RefusedFile is a file of a DeviceList the host could not use.
type RefusedFile struct {
	// File is relative to the configuration directory.
	File string
	// Detail says what is wrong and on which line.
	Detail string
	// Kept reports that the last version the host could use applies instead.
	Kept bool
}

// DeviceFiles reads a person's protection lists. A file it cannot use never
// drops the protections it held: the last version the host could use stays in
// force, and Refused reports the file.
type DeviceFiles struct {
	dir string

	mu      sync.Mutex
	refused map[string]RefusedFile
}

// NewDeviceFiles reads from a configuration directory. An empty directory has
// no files.
func NewDeviceFiles(configDir string) *DeviceFiles {
	return &DeviceFiles{dir: strings.TrimSpace(configDir), refused: map[string]RefusedFile{}}
}

// Refused returns the files the host could not use, sorted by name.
func (f *DeviceFiles) Refused() []RefusedFile {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]RefusedFile, 0, len(f.refused))
	for _, file := range f.refused {
		out = append(out, file)
	}
	slices.SortFunc(out, func(a, b RefusedFile) int { return strings.Compare(a.File, b.File) })
	return out
}

// Read passes the list's file to use. When use returns an error it must have
// changed nothing; it is then called with the version it last accepted. A
// deleted file ends its protections.
func (f *DeviceFiles) Read(list DeviceList, use func(data []byte) error) {
	f.read(string(list), use)
}

// ReadFolder is Read for each YAML file of a list that is a folder.
func (f *DeviceFiles) ReadFolder(list DeviceList, use func(name string, data []byte) error) {
	if f == nil || f.dir == "" {
		return
	}
	folder := string(list)
	kept, err := yamlNames(f.kept(folder))
	if err != nil {
		slog.Warn("kept protection files could not be listed", "folder", folder, "error", err)
	}
	current, err := yamlNames(f.current(folder))
	if err != nil {
		if len(kept) == 0 {
			f.refuse(RefusedFile{File: folder, Detail: err.Error()})
		}
		for _, name := range kept {
			f.useKept(path.Join(folder, name), err.Error(), func(data []byte) error { return use(name, data) })
		}
		return
	}
	names := slices.Concat(current, kept)
	slices.Sort(names)
	for _, name := range slices.Compact(names) {
		f.read(path.Join(folder, name), func(data []byte) error { return use(name, data) })
	}
}

func (f *DeviceFiles) read(file string, use func([]byte) error) {
	if f == nil || f.dir == "" {
		return
	}
	data, err := os.ReadFile(f.current(file))
	if missing(f.current(file), err) {
		if err := os.Remove(f.kept(file)); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("a kept protection file could not be removed", "file", file, "error", err)
		}
		return
	}
	if err == nil {
		err = use(data)
	}
	if err != nil {
		f.useKept(file, describe(data, err), use)
		return
	}
	if kept, err := os.ReadFile(f.kept(file)); err == nil && bytes.Equal(kept, data) {
		return
	}
	if _, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: f.dir, Rel: path.Join(enginepaths.KeptProtectionsDirName, file)},
		Source:   bytes.NewReader(data), Mode: 0o600, DirMode: 0o700,
	}); err != nil {
		slog.Warn("a protection file could not be kept", "file", file, "error", err)
	}
}

func (f *DeviceFiles) useKept(file, detail string, use func([]byte) error) {
	data, err := os.ReadFile(f.kept(file))
	if err == nil {
		err = use(data)
	}
	f.refuse(RefusedFile{File: file, Detail: detail, Kept: err == nil})
}

func (f *DeviceFiles) refuse(file RefusedFile) {
	slog.Warn("a protection file was refused", "file", file.File, "detail", file.Detail, "kept", file.Kept)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refused[file.File] = file
}

func (f *DeviceFiles) current(file string) string {
	return filepath.Join(f.dir, filepath.FromSlash(file))
}

func (f *DeviceFiles) kept(file string) string {
	return filepath.Join(enginepaths.KeptProtectionFilesRootUnder(f.dir), filepath.FromSlash(file))
}

// missing reports that nothing stands at name. A link to a missing file is
// something the person placed and the host cannot read.
func missing(name string, err error) bool {
	if !errors.Is(err, os.ErrNotExist) {
		return false
	}
	_, err = os.Lstat(name)
	return errors.Is(err, os.ErrNotExist)
}

func yamlNames(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if missing(dir, err) {
			return nil, nil
		}
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".yaml") {
			names = append(names, entry.Name())
		}
	}
	return names, nil
}

// describe words a refusal for the person, with the line of a refused entry.
func describe(data []byte, err error) string {
	if errors.Is(err, io.EOF) {
		return "The file has no entries. Delete it to remove its protections."
	}
	var entry *EntryError
	if !errors.As(err, &entry) {
		return err.Error()
	}
	var root yaml.Node
	if yaml.Unmarshal(data, &root) != nil || len(root.Content) == 0 {
		return err.Error()
	}
	return fmt.Sprintf("line %d: %v", lineOf(root.Content[0], entry.At), err)
}

// lineOf follows at as far as the document goes.
func lineOf(node *yaml.Node, at []any) int {
	for _, step := range at {
		next := child(node, step)
		if next == nil {
			break
		}
		node = next
	}
	return node.Line
}

func child(node *yaml.Node, step any) *yaml.Node {
	switch step := step.(type) {
	case int:
		if node.Kind == yaml.SequenceNode && step < len(node.Content) {
			return node.Content[step]
		}
	case string:
		if node.Kind != yaml.MappingNode {
			return nil
		}
		for i := 0; i+1 < len(node.Content); i += 2 {
			if node.Content[i].Value == step {
				return node.Content[i+1]
			}
		}
	}
	return nil
}
