package blueprintfiles

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/blueprintfile"
	"github.com/lycaon/lycaon/internal/fseffect"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowvalidation "github.com/lycaon/lycaon/internal/workflow/validation"
)

// ParseBlueprintFrontmatter reads YAML frontmatter from a markdown file and returns selected keys.
// Missing or corrupt frontmatter yields an empty map (not an error).
func ParseBlueprintFrontmatter(ctx context.Context, plans Settler, projectID, projectDir, relPath string, keys []string) (map[string]string, error) {
	content, err := ReadBlueprintFile(ctx, plans, projectID, projectDir, relPath)
	if err != nil {
		return nil, err
	}
	fm, _ := blueprintfile.SplitMarkdownFrontmatter(content)
	if len(fm) == 0 {
		return map[string]string{}, nil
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
	return out, nil
}

// LoadBlueprintView loads manifest blueprint frontmatter for inject.
func LoadBlueprintView(ctx context.Context, plans Settler, projectID, projectDir string, bp *workflowdef.BlueprintDef) (map[string]string, error) {
	if bp == nil {
		return nil, nil
	}
	return ParseBlueprintFrontmatter(ctx, plans, projectID, projectDir, bp.Path, bp.Frontmatter)
}

// WriteBlueprintFile writes governing markdown to a project-relative convention
// path, creating the convention directory and refusing symlink traversal at any
// component beneath projectDir.
func WriteBlueprintFile(ctx context.Context, plans Settler, projectID, projectDir, relPath, content string) error {
	if err := plans.Settle(ctx, projectID, relPath); err != nil {
		return err
	}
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
func ReadBlueprintFile(ctx context.Context, plans Settler, projectID, projectDir, relPath string) (string, error) {
	if err := plans.Settle(ctx, projectID, relPath); err != nil {
		return "", err
	}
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
