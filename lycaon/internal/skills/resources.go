package skills

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"
)

// Pack markdown references render through the skill template by default;
// project resources remain literal.
func (s Skill) TemplatesResource(resource string) bool {
	return !s.Project && isPackMarkdownResource(resource)
}

func isPackMarkdownResource(resource string) bool {
	return strings.HasPrefix(resource, "references/") && strings.HasSuffix(resource, ".md")
}

// MarkdownResources lists the bundled pack markdown references that render
// through the skill template.
func (s Skill) MarkdownResources() []string {
	if s.Project || s.resourceFS == nil || strings.TrimSpace(s.resourceRoot) == "" {
		return nil
	}
	refsRoot := "references"
	if s.resourceRoot != "." {
		refsRoot = path.Join(s.resourceRoot, "references")
	}
	var out []string
	_ = fs.WalkDir(s.resourceFS, refsRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // missing or unreadable references tree yields no markdown resources
		}
		if p == refsRoot {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return nil //nolint:nilerr // skip unreadable metadata
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() || !info.Mode().IsRegular() {
			return nil
		}
		rel := p
		if s.resourceRoot != "." {
			rel = strings.TrimPrefix(strings.TrimPrefix(p, s.resourceRoot), "/")
		}
		if isPackMarkdownResource(rel) {
			out = append(out, rel)
		}
		return nil
	})
	sort.Strings(out)
	return out
}

// ResourceCatalog holds the bounded display list shown on skill activation.
type ResourceCatalog struct {
	Visible []string
	Omitted int
}

// DiscoverBundledResources builds the bounded display list for a skill directory.
func DiscoverBundledResources(fsys fs.FS, root string) ResourceCatalog {
	if fsys == nil || strings.TrimSpace(root) == "" {
		return ResourceCatalog{}
	}
	var found []string
	visited := 0
	_ = fs.WalkDir(fsys, root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // skip unreadable entry
		}
		if p == root {
			return nil
		}
		visited++
		if visited > ResourceWalkMax {
			return fs.SkipAll
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return nil //nolint:nilerr // skip unreadable metadata
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		if d.Name() == "SKILL.md" {
			return nil
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(p, root), "/")
		if rel == "" {
			return nil
		}
		found = append(found, rel)
		return nil
	})
	sort.Strings(found)
	if len(found) <= ResourceListMax {
		return ResourceCatalog{Visible: found}
	}
	return ResourceCatalog{
		Visible: append([]string(nil), found[:ResourceListMax]...),
		Omitted: len(found) - ResourceListMax,
	}
}

// HostDirFS returns an fs.FS rooted at dir that confines every open via
// os.OpenRoot and rejects symlinks on every path component.
func HostDirFS(dir string) fs.FS {
	return hostDirFS(dir)
}

type hostDirFS string

type rootBoundFile struct {
	*os.File
	root *os.Root
}

func (f *rootBoundFile) Close() error {
	fileErr := f.File.Close()
	rootErr := f.root.Close()
	if fileErr != nil {
		return fileErr
	}
	return rootErr
}

func (d hostDirFS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	root, err := os.OpenRoot(string(d))
	if err != nil {
		return nil, err
	}
	if err := rejectSymlinkComponents(name, root.Lstat); err != nil {
		_ = root.Close()
		return nil, err
	}
	f, err := root.Open(name)
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	return &rootBoundFile{File: f, root: root}, nil
}

func (d hostDirFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrInvalid}
	}
	root, err := os.OpenRoot(string(d))
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	if err := rejectSymlinkComponents(name, root.Lstat); err != nil {
		return nil, err
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	return entries, nil
}

func (d hostDirFS) Lstat(name string) (fs.FileInfo, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "lstat", Path: name, Err: fs.ErrInvalid}
	}
	root, err := os.OpenRoot(string(d))
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return root.Lstat(name)
}

func (d hostDirFS) ReadLink(name string) (string, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "readlink", Path: name, Err: fs.ErrInvalid}
	}
	root, err := os.OpenRoot(string(d))
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return root.Readlink(name)
}

func rejectSymlinkComponents(name string, lstat func(string) (fs.FileInfo, error)) error {
	if name == "." {
		return nil
	}
	parts := strings.Split(name, "/")
	prefix := ""
	for _, part := range parts {
		if prefix == "" {
			prefix = part
		} else {
			prefix += "/" + part
		}
		info, err := lstat(prefix)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("resource path traverses symlink: %s", prefix)
		}
	}
	return nil
}
