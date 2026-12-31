package project

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/sandbox"
)

// HostProjectsDirName is the per-project host-data tree under the sidecar data dir.
const HostProjectsDirName = "projects"

// validProjectStorageID requires a single local path component for project storage identity.
func validProjectStorageID(projectID string) bool {
	if projectID == "" || projectID == "." || projectID == ".." {
		return false
	}
	if strings.ContainsAny(projectID, `/\`) {
		return false
	}
	return filepath.IsLocal(projectID) && filepath.Clean(projectID) == projectID && filepath.Base(projectID) == projectID
}

// HostDataDir returns dataDir/projects/{projectID}; an empty dataDir means
// configdir.UserConfigDir, the sidecar data root holding store.db.
// Empty or invalid projectID returns "".
func HostDataDir(dataDir, projectID string) string {
	projectID = strings.TrimSpace(projectID)
	if !validProjectStorageID(projectID) {
		return ""
	}
	base := strings.TrimSpace(dataDir)
	if base == "" {
		var err error
		base, err = configdir.UserConfigDir()
		if err != nil || base == "" {
			return ""
		}
	}
	return filepath.Join(base, HostProjectsDirName, projectID)
}

// HostDataDirs lists every per-project host data tree under the data dir.
func HostDataDirs(dataDir string) ([]string, error) {
	sample := HostDataDir(dataDir, "sample")
	if sample == "" {
		return nil, fmt.Errorf("host data dir unavailable")
	}
	parent := filepath.Dir(sample)
	entries, err := os.ReadDir(parent)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	dirs := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			dirs = append(dirs, filepath.Join(parent, entry.Name()))
		}
	}
	return dirs, nil
}

// EnsureHostDataDir creates HostDataDir at 0700 when missing.
func EnsureHostDataDir(dataDir, projectID string) (string, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return "", fmt.Errorf("project id required for host data dir")
	}
	if !validProjectStorageID(projectID) {
		return "", fmt.Errorf("invalid project storage id %q", projectID)
	}
	dir := HostDataDir(dataDir, projectID)
	if dir == "" {
		return "", fmt.Errorf("project id required for host data dir")
	}
	projectsParent := filepath.Dir(dir)
	if err := os.MkdirAll(projectsParent, 0o700); err != nil {
		return "", fmt.Errorf("create host data dir: %w", err)
	}
	parentRoot, err := os.OpenRoot(projectsParent)
	if err != nil {
		return "", fmt.Errorf("create host data dir: %w", err)
	}
	defer func() { _ = parentRoot.Close() }()
	if err := parentRoot.MkdirAll(projectID, 0o700); err != nil {
		return "", fmt.Errorf("create host data dir: %w", err)
	}
	return dir, nil
}

// HostSubdir returns EnsureHostDataDir/.../rel under the project host tree.
func HostSubdir(dataDir, projectID, rel string) (string, error) {
	root, err := EnsureHostDataDir(dataDir, projectID)
	if err != nil {
		return "", err
	}
	rel = filepath.ToSlash(strings.TrimSpace(rel))
	if rel == "" || strings.HasPrefix(rel, "/") || sandbox.HasParentTraversal(rel) {
		return "", fmt.Errorf("invalid host subdir %q", rel)
	}
	cleanRel := filepath.Clean(filepath.FromSlash(rel))
	if cleanRel == "." || !filepath.IsLocal(cleanRel) {
		return "", fmt.Errorf("invalid host subdir %q", rel)
	}
	projectRoot, err := os.OpenRoot(root)
	if err != nil {
		return "", err
	}
	defer func() { _ = projectRoot.Close() }()
	if err := projectRoot.MkdirAll(cleanRel, 0o700); err != nil {
		return "", err
	}
	return filepath.Join(root, cleanRel), nil
}

// PathKeyedHostDataDir returns a stable host-data tree for a workspace path when
// no project_id is available (e.g. code_scans keyed by canonical_path).
func PathKeyedHostDataDir(dataDir, workspacePath string) string {
	if strings.TrimSpace(workspacePath) == "" {
		return ""
	}
	workspacePath = filepath.Clean(workspacePath)
	sum := sha256.Sum256([]byte(workspacePath))
	return HostDataDir(dataDir, "path-"+hex.EncodeToString(sum[:8]))
}

// IsPathKeyedHostDataDirName reports whether name matches the path-<16-hex>
// directory format written by PathKeyedHostDataDir.
func IsPathKeyedHostDataDirName(name string) bool {
	rest, ok := strings.CutPrefix(name, "path-")
	if !ok || len(rest) != 16 {
		return false
	}
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// OSVCacheDir returns the machine-wide OSV DB cache under the sidecar data dir
// (shared across projects — the zip is not project content).
func OSVCacheDir(dataDir string) string {
	base := strings.TrimSpace(dataDir)
	if base == "" {
		var err error
		base, err = configdir.UserConfigDir()
		if err != nil || base == "" {
			return ""
		}
	}
	return filepath.Join(base, enginepaths.CacheDirName, "osv")
}

// EnsureOSVCacheDir creates OSVCacheDir at 0750 when missing.
func EnsureOSVCacheDir(dataDir string) (string, error) {
	dir := OSVCacheDir(dataDir)
	if dir == "" {
		return "", fmt.Errorf("data dir required for osv cache")
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", fmt.Errorf("create osv cache: %w", err)
	}
	return dir, nil
}

// RemoveDraftScratch deletes the project's engine-managed draft, also where a
// save left it aside.
func RemoveDraftScratch(dataDir, projectID string) error {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return nil
	}
	base := strings.TrimSpace(dataDir)
	if base == "" {
		var err error
		base, err = configdir.UserConfigDir()
		if err != nil {
			return err
		}
	}
	draft := enginepaths.DraftWorkspaceUnder(base, projectID)
	return errors.Join(bloblifecycle.RemoveTree(base, draft), bloblifecycle.RemoveTree(base, promotedDraftRemovalPath(draft)))
}

// ReconcileHostStorage removes project and draft trees whose project IDs no
// longer exist in the durable registry. A live project keeps the draft that a
// save moved aside. Path-keyed host trees (path-<digest>) belong to scan spill
// reconciliation so running or retained scans keep their saved parts.
func ReconcileHostStorage(dataDir string, liveProjectIDs map[string]struct{}) (int, error) {
	dataDir = strings.TrimSpace(dataDir)
	if dataDir == "" {
		return 0, fmt.Errorf("project host reconciliation requires data dir")
	}
	var removed int
	var errs []error
	roots := []struct {
		path   string
		isLive func(string) bool
	}{
		{
			path: filepath.Join(dataDir, HostProjectsDirName),
			isLive: func(name string) bool {
				if IsPathKeyedHostDataDirName(name) {
					return true
				}
				_, live := liveProjectIDs[name]
				return live
			},
		},
		{
			path: enginepaths.DraftsRootUnder(dataDir),
			isLive: func(name string) bool {
				return isLiveDraftEntry(name, liveProjectIDs)
			},
		},
	}
	for _, root := range roots {
		entries, err := os.ReadDir(root.path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("read %s: %w", root.path, err))
			continue
		}
		for _, entry := range entries {
			if root.isLive(entry.Name()) {
				continue
			}
			path := filepath.Join(root.path, entry.Name())
			if err := bloblifecycle.RemoveTree(dataDir, path); err != nil {
				errs = append(errs, fmt.Errorf("remove orphan %s: %w", path, err))
				continue
			}
			removed++
		}
	}
	return removed, errors.Join(errs...)
}

func isLiveDraftEntry(name string, liveProjectIDs map[string]struct{}) bool {
	if _, live := liveProjectIDs[name]; live {
		return true
	}
	if base, ok := strings.CutSuffix(name, promotedDraftRemovalSuffix); ok && base != "" {
		_, live := liveProjectIDs[base]
		return live
	}
	return false
}

// PathKeyedHostDataDirs enumerates historical workspaces for recovery.
// A path key replaced by a file or symlink cannot establish absence.
func PathKeyedHostDataDirs(dataDir string) ([]string, error) {
	sample := PathKeyedHostDataDir(dataDir, ".")
	if sample == "" {
		return nil, errors.New("host data directory unavailable")
	}
	parent := filepath.Dir(sample)
	entries, err := os.ReadDir(parent)
	if err != nil {
		return nil, err
	}
	var dirs []string
	for _, entry := range entries {
		name := entry.Name()
		key, ok := strings.CutPrefix(name, "path-")
		if !ok || len(name) != len(filepath.Base(sample)) {
			continue
		}
		if _, err := hex.DecodeString(key); err != nil {
			continue
		}
		if !entry.IsDir() {
			return nil, fmt.Errorf("invalid workspace data directory %s", name)
		}
		dirs = append(dirs, filepath.Join(parent, name))
	}
	return dirs, nil
}
