package blueprintfiles

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/blueprintfile"
	"github.com/lycaon/lycaon/internal/fseffect"
	workflowvalidation "github.com/lycaon/lycaon/internal/workflow/validation"
)

// Content reads the blueprint of a workflow, empty when the project has no such
// file. A project folder that is not there answers nothing about its files.
func Content(projectDir, relPath string) (string, error) {
	projectDir = strings.TrimSpace(projectDir)
	if projectDir == "" || strings.TrimSpace(relPath) == "" {
		return "", nil
	}
	if _, err := os.Stat(projectDir); err != nil {
		return "", err
	}
	content, err := ReadBlueprintFile(projectDir, relPath)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, os.ErrInvalid) {
		return "", nil
	}
	return content, err
}

// WriteBlueprintFile writes governing markdown to a project-relative convention
// path, creating the convention directory and refusing symlink traversal at any
// component beneath projectDir.
func WriteBlueprintFile(projectDir, relPath, content string) error {
	projectDir = strings.TrimSpace(projectDir)
	relPath = strings.TrimSpace(relPath)
	if projectDir == "" || relPath == "" || !filepath.IsAbs(projectDir) {
		return os.ErrInvalid
	}
	_, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: projectDir, Rel: filepath.FromSlash(relPath)},
		Source:   strings.NewReader(content),
		Mode:     blueprint.FileMode,
		DirMode:  blueprint.DirMode,
	})
	return err
}

// ParsePlanBlueprintFrontmatter reads YAML frontmatter keys from plan markdown content.
func ParsePlanBlueprintFrontmatter(content string, keys []string) map[string]string {
	fm, _ := blueprintfile.SplitMarkdownFrontmatter(content)
	if len(fm) == 0 {
		return map[string]string{}
	}
	out := map[string]string{}
	for _, key := range keys {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		if v, ok := fm[key]; ok && v != nil {
			out[key] = strings.TrimSpace(fmt.Sprint(v))
		}
	}
	return out
}

// maxBlueprintFileBytes bounds a single workflow blueprint file read.
var maxBlueprintFileBytes int64 = 4 << 20

// ReadBlueprintFile reads a project-relative blueprint path confined to projectDir.
func ReadBlueprintFile(projectDir, relPath string) (string, error) {
	projectDir = strings.TrimSpace(projectDir)
	cleanRel, ok := workflowvalidation.ProjectRelativePath(relPath)
	if projectDir == "" || !ok {
		return "", os.ErrInvalid
	}
	root, err := os.OpenRoot(projectDir)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()
	linfo, err := root.Lstat(cleanRel)
	if err != nil {
		return "", err
	}
	if linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
		return "", os.ErrInvalid
	}
	f, err := root.Open(cleanRel)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	finfo, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !finfo.Mode().IsRegular() || !os.SameFile(linfo, finfo) {
		return "", os.ErrInvalid
	}
	limit := maxBlueprintFileBytes
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return "", err
	}
	if int64(len(data)) > limit {
		return "", fmt.Errorf("blueprint file exceeds %d byte limit", limit)
	}
	return string(data), nil
}
