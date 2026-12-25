package blueprint

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/pkg/api"
)

// RootResolver maps a project id to its primary workspace path.
type RootResolver func(ctx context.Context, projectID string) (string, error)

// FileStore implements Store against `<overlay>/blueprints/**/*.md` on disk.
type FileStore struct {
	ResolveRoot RootResolver
	// settle runs before every use of a project's plan files, with the paths
	// of the plans in use.
	settle func(ctx context.Context, projectID string, paths ...string) error
}

// NewFileStore creates a convention filesystem blueprint store.
func NewFileStore(resolve RootResolver) *FileStore {
	return &FileStore{ResolveRoot: resolve}
}

// root settles the plan at path before it hands out the project's folder.
func (s *FileStore) root(ctx context.Context, projectID, path string) (string, error) {
	root, err := s.resolveRoot(ctx, projectID)
	if err != nil {
		return "", err
	}
	if s.settle != nil {
		if err := s.settle(ctx, strings.TrimSpace(projectID), path); err != nil {
			return "", err
		}
	}
	return root, nil
}

func (s *FileStore) resolveRoot(ctx context.Context, projectID string) (string, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return "", fmt.Errorf("project_id required")
	}
	if s == nil || s.ResolveRoot == nil {
		return "", fmt.Errorf("project root resolver not configured")
	}
	root, err := s.ResolveRoot(ctx, projectID)
	if err != nil {
		return "", err
	}
	root = strings.TrimSpace(root)
	if root == "" {
		return "", fmt.Errorf("project has no workspace root")
	}
	if !filepath.IsAbs(root) {
		return "", fmt.Errorf("project workspace root must be absolute")
	}
	return root, nil
}

// Create writes a new draft blueprint file under the convention.
func (s *FileStore) Create(ctx context.Context, bp *api.Blueprint) error {
	if bp == nil {
		return fmt.Errorf("blueprint required")
	}
	if bp.ID == "" {
		bp.ID = uuid.NewString()
	}
	root, err := s.root(ctx, bp.ProjectID, bp.Path)
	if err != nil {
		return err
	}
	path := strings.TrimSpace(bp.Path)
	if path == "" {
		path = s.mintPath(root, bp.Title, "")
	}
	if err := ValidateConventionPath(path); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(path))); err == nil {
		path = s.mintPath(root, bp.Title, "")
		if err := ValidateConventionPath(path); err != nil {
			return err
		}
	}
	content := bp.Content
	if strings.TrimSpace(content) == "" {
		content = EnsureTitleFrontmatter("", bp.Title)
	} else {
		content = ResetToDraftFrontmatter(content)
		if ParseTitleFrontmatter(content) == "" && strings.TrimSpace(bp.Title) != "" {
			content = EnsureTitleFrontmatter(content, bp.Title)
		}
	}
	content = EnsureIDFrontmatter(content, bp.ID)
	content = SetUpdatedAtFrontmatter(content, time.Now())
	// A destination created during planning belongs to another writer.
	if _, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: root, Rel: filepath.FromSlash(path)},
		Source:   strings.NewReader(content),
		Mode:     FileMode,
		DirMode:  DirMode,
		BeforeCommit: func(target fseffect.Target, _ fseffect.Result) error {
			if _, statErr := target.Lstat(); statErr == nil {
				return ErrPathTaken
			} else if !os.IsNotExist(statErr) {
				return statErr
			}
			return nil
		},
	}); err != nil {
		return err
	}
	bp.Path = path
	bp.Content = content
	bp.Status = ParseStatusFrontmatter(content)
	if bp.Status == "" {
		bp.Status = api.BlueprintStatusDraft
	}
	if bp.Version == 0 {
		bp.Version = 1
	}
	bp.UpdatedAt, _ = ParseUpdatedAtFrontmatter(content)
	if title := ParseTitleFrontmatter(content); title != "" {
		bp.Title = title
	}
	return nil
}

// Get loads a blueprint by project-relative path.
func (s *FileStore) Get(ctx context.Context, projectID, path string) (*api.Blueprint, error) {
	path = filepath.ToSlash(strings.TrimSpace(path))
	if err := ValidateConventionPath(path); err != nil {
		return nil, ErrNotFound
	}
	root, err := s.root(ctx, projectID, path)
	if err != nil {
		return nil, err
	}
	data, err := readBlueprintUnderRoot(root, path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	content := string(data)
	id := Identity(projectID, path, content)
	title := ParseTitleFrontmatter(content)
	if title == "" {
		title = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	}
	updatedAt, _ := ParseUpdatedAtFrontmatter(content)
	return &api.Blueprint{
		ID:        id,
		ProjectID: projectID,
		Title:     title,
		Path:      path,
		Content:   content,
		Status:    ParseStatusFrontmatter(content),
		Version:   1,
		UpdatedAt: updatedAt,
	}, nil
}

// UpdateContent rejects changes based on stale content.
func (s *FileStore) UpdateContent(ctx context.Context, projectID, path, content, expectDigest string) (*api.Blueprint, error) {
	path = filepath.ToSlash(strings.TrimSpace(path))
	if err := ValidateConventionPath(path); err != nil {
		return nil, err
	}
	if strings.TrimSpace(expectDigest) == "" {
		return nil, fmt.Errorf("blueprint update requires the digest it was computed from")
	}
	root, err := s.root(ctx, projectID, path)
	if err != nil {
		return nil, err
	}
	existing, err := readBlueprintUnderRoot(root, path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	content = EnsureIDFrontmatter(content, Identity(projectID, path, string(existing)))
	content = SetUpdatedAtFrontmatter(content, time.Now())
	if _, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: root, Rel: filepath.FromSlash(path)},
		Source:   strings.NewReader(content),
		Mode:     FileMode,
		DirMode:  DirMode,
		BeforeCommit: func(target fseffect.Target, _ fseffect.Result) error {
			return requireDigest(target, expectDigest)
		},
	}); err != nil {
		return nil, err
	}
	return s.Get(ctx, projectID, path)
}

// FreePath returns an unused convention path for title, treating except as free.
func (s *FileStore) FreePath(ctx context.Context, projectID, title, except string) (string, error) {
	root, err := s.root(ctx, projectID, except)
	if err != nil {
		return "", err
	}
	return s.mintPath(root, title, except), nil
}

func (s *FileStore) mintPath(root, title, except string) string {
	except = filepath.ToSlash(strings.TrimSpace(except))
	return MintUniquePath(title, time.Now(), func(rel string) bool {
		if except != "" && rel == except {
			return false
		}
		_, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
		return err == nil
	})
}

// identify returns the declared id and the identity of the plan file at path.
func (s *FileStore) identify(ctx context.Context, projectID, path string) (planID, entry string, err error) {
	path = filepath.ToSlash(strings.TrimSpace(path))
	if err := ValidateConventionPath(path); err != nil {
		return "", "", err
	}
	root, err := s.resolveRoot(ctx, projectID)
	if err != nil {
		return "", "", err
	}
	readRoot, err := fseffect.OpenReadRoot(root)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = readRoot.Close() }()
	data, err := readBlueprintFile(readRoot, path)
	if err != nil {
		return "", "", err
	}
	entry, err = fspath.EntryIdentity(filepath.Join(root, filepath.FromSlash(path)))
	if errors.Is(err, fs.ErrNotExist) {
		return "", "", ErrNotFound
	}
	return ParseIDFrontmatter(string(data)), entry, err
}

// locate returns which of the two paths of a move holds its file, or no path.
// Saving an edit can replace the file itself, and the edit can drop the id; it
// is the same plan as long as one of the two matches or nothing else could.
func (s *FileStore) locate(ctx context.Context, move Move) (path, entry string, err error) {
	type found struct{ planID, entry string }
	var at [2]*found
	paths := [2]string{move.To, move.From}
	for i, path := range paths {
		planID, entry, err := s.identify(ctx, move.ProjectID, path)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return "", "", err
		}
		at[i] = &found{planID: planID, entry: entry}
	}
	for i, file := range at {
		if file != nil && fspath.SameEntryAcrossRestart(move.Entry, file.entry) {
			return paths[i], file.entry, nil
		}
	}
	for i, file := range at {
		if file != nil && move.PlanID != "" && file.planID == move.PlanID {
			return paths[i], file.entry, nil
		}
	}
	if to := at[0]; to != nil && at[1] == nil && to.planID == "" {
		return move.To, to.entry, nil
	}
	return "", "", nil
}

// move renames the identified file and never replaces another one.
func (s *FileStore) move(ctx context.Context, projectID, from, to, entry string) error {
	for _, path := range []string{from, to} {
		if err := ValidateConventionPath(path); err != nil {
			return err
		}
	}
	root, err := s.resolveRoot(ctx, projectID)
	if err != nil {
		return err
	}
	err = fseffect.RenameGuarded(root, filepath.FromSlash(from), filepath.FromSlash(to), entry)
	if errors.Is(err, fs.ErrExist) {
		return ErrPathTaken
	}
	return err
}

// requireDigest refuses the commit unless the destination still holds want.
func requireDigest(target fseffect.Target, want string) error {
	f, err := target.Open()
	if err != nil {
		if os.IsNotExist(err) {
			return ErrNotFound
		}
		return err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return ErrNotFound
	}
	current, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	if ContentDigest(string(current)) != want {
		return ErrContentChanged
	}
	return nil
}

func readBlueprintFile(readRoot *fseffect.ReadRoot, rel string) ([]byte, error) {
	f, err := readRoot.Open(filepath.FromSlash(rel))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, ErrNotFound
	}
	return io.ReadAll(f)
}

func readBlueprintUnderRoot(root, rel string) ([]byte, error) {
	readRoot, err := fseffect.OpenReadRoot(root)
	if err != nil {
		return nil, err
	}
	defer func() { _ = readRoot.Close() }()
	return readBlueprintFile(readRoot, rel)
}

// Delete removes the blueprint file at path.
func (s *FileStore) Delete(ctx context.Context, projectID, path string) error {
	path = filepath.ToSlash(strings.TrimSpace(path))
	if err := ValidateConventionPath(path); err != nil {
		return ErrNotFound
	}
	root, err := s.root(ctx, projectID, path)
	if err != nil {
		return err
	}
	err = fseffect.Remove(fseffect.RemoveRequest{
		Location: fseffect.Location{Root: root, Rel: filepath.FromSlash(path)},
		BeforeCommit: func(target fseffect.Target) error {
			info, statErr := target.Lstat()
			if statErr != nil {
				return statErr
			}
			if !info.Mode().IsRegular() {
				return ErrNotFound
			}
			return nil
		},
	})
	if err != nil {
		if os.IsNotExist(err) {
			return ErrNotFound
		}
		return err
	}
	return nil
}

// List walks the convention tree, newest first.
func (s *FileStore) List(ctx context.Context, projectID string) ([]api.BlueprintSummary, error) {
	// The list names files as they are. Opening the plan of an unfinished move
	// reports it.
	root, err := s.root(ctx, projectID, BlueprintsDir())
	if err != nil {
		return nil, err
	}
	readRoot, err := fseffect.OpenReadRoot(root)
	if err != nil {
		if os.IsNotExist(err) {
			return []api.BlueprintSummary{}, nil
		}
		return nil, err
	}
	defer func() { _ = readRoot.Close() }()
	base := filepath.Join(root, filepath.FromSlash(BlueprintsDir()))
	var entries []api.BlueprintSummary
	_ = filepath.WalkDir(base, func(abs string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(strings.ToLower(name), ".md") {
			return nil
		}
		rel, err := filepath.Rel(root, abs)
		if err != nil {
			return nil //nolint:nilerr // WalkDir visitor: skip a path outside the root, do not abort the scan
		}
		rel = filepath.ToSlash(rel)
		if err := ValidateConventionPath(rel); err != nil {
			return nil //nolint:nilerr // WalkDir visitor: skip a non-conventional path, do not abort the scan
		}
		data, err := readBlueprintFile(readRoot, rel)
		if err != nil {
			return nil //nolint:nilerr // WalkDir visitor: skip unreadable or escaping entry, do not abort the scan
		}
		content := string(data)
		id := Identity(projectID, rel, content)
		title := ParseTitleFrontmatter(content)
		if title == "" {
			title = strings.TrimSuffix(name, filepath.Ext(name))
		}
		updatedAt, _ := ParseUpdatedAtFrontmatter(content)
		entries = append(entries, api.BlueprintSummary{
			ID:        id,
			Title:     title,
			Path:      rel,
			Status:    ParseStatusFrontmatter(content),
			Version:   1,
			UpdatedAt: updatedAt,
		})
		return nil
	})
	sort.SliceStable(entries, func(i, j int) bool {
		if !entries[i].UpdatedAt.Equal(entries[j].UpdatedAt) {
			return entries[i].UpdatedAt.After(entries[j].UpdatedAt)
		}
		return entries[i].Path < entries[j].Path
	})
	if entries == nil {
		entries = []api.BlueprintSummary{}
	}
	return entries, nil
}

var _ Store = (*FileStore)(nil)
