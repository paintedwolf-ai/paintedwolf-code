package skills

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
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
func (s Skill) MarkdownResources() ([]string, error) {
	if s.Project || s.resourceFS == nil || strings.TrimSpace(s.resourceRoot) == "" {
		return nil, nil
	}
	// An inventoried template must still be read even if it disappears
	// before validation. A partial inventory also needs the rest of the tree.
	out := slices.Clone(s.templates)
	if !s.ResourcesIncomplete {
		return out, nil
	}
	refsRoot := "references"
	if s.resourceRoot != "." {
		refsRoot = path.Join(s.resourceRoot, "references")
	}
	err := fs.WalkDir(s.resourceFS, refsRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == refsRoot && d == nil && errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if p == refsRoot {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return infoErr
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
	if err != nil {
		return nil, fmt.Errorf("list references for skill %q: %w", s.Name, err)
	}
	sort.Strings(out)
	return slices.Compact(out), nil
}

// ResourceCatalog holds the bounded display list shown on skill activation.
type ResourceCatalog struct {
	Visible    []string
	Omitted    int
	Incomplete bool
	templates  []string
}

// DiscoverBundledResources builds the bounded display list for a skill directory.
func DiscoverBundledResources(fsys fs.FS, root string) ResourceCatalog {
	if fsys == nil || strings.TrimSpace(root) == "" {
		return ResourceCatalog{}
	}
	var found []string
	incomplete := false
	visited := 0
	_ = fs.WalkDir(fsys, root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			incomplete = true
			return nil
		}
		if p == root {
			return nil
		}
		visited++
		if visited > ResourceWalkMax {
			incomplete = true
			return fs.SkipAll
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			incomplete = true
			return nil
		}
		if info.Mode()&os.ModeSymlink != 0 || d.IsDir() {
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		if d.Name() == "SKILL.md" {
			return nil
		}
		rel := strings.TrimPrefix(p, root+"/")
		if rel == "" {
			return nil
		}
		found = append(found, rel)
		return nil
	})
	sort.Strings(found)
	catalog := ResourceCatalog{Incomplete: incomplete, Visible: found}
	for _, name := range found {
		if isPackMarkdownResource(name) {
			catalog.templates = append(catalog.templates, name)
		}
	}
	if len(found) > ResourceListMax {
		catalog.Visible = found[:ResourceListMax:ResourceListMax]
		if !incomplete {
			catalog.Omitted = len(found) - ResourceListMax
		}
	}
	return catalog
}

// HostDirFS applies the same descriptor walk to project and installed resources.
func HostDirFS(dir string) fs.FS {
	return hostDirFS(dir)
}

type hostDirFS string

func (d hostDirFS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	root, err := fseffect.OpenReadRoot(string(d))
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	file, _, directory, err := root.OpenCanonicalEntry(name)
	if err != nil {
		return nil, err
	}
	if directory {
		return root.Open(name)
	}
	return file, nil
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
