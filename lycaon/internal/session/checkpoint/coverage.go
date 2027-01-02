package checkpoint

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/store/checkpointrefs"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/sourcerewind"
	"github.com/lycaon/lycaon/pkg/api"
)

// CheckCoverage blocks a rewind when checkpoint metadata shows host mutations
// missing source authorship.
func CheckCoverage(ctx context.Context, stateRoot string, repository References, p *project.Project, rootSession string, anchors []string, op *sourcerewind.Operation) error {
	issues := []sourceledger.RewindIssue{}
	projectDirs := make([]string, 0, len(p.Roots))
	for _, root := range p.Roots {
		projectDirs = append(projectDirs, root.Path)
	}
	for _, anchor := range anchors {
		raw, err := repository.ReadCheckpointForRewind(ctx, rootSession, anchor)
		if errors.Is(err, checkpointrefs.ErrMissing) {
			continue
		}
		if err != nil {
			return err
		}
		man, err := decodeManifestWithTruncatedMarker(raw, stateRoot, projectDirs, rootSession, anchor)
		if err != nil {
			return err
		}
		if man.SessionID != rootSession || man.AnchorMessageID != anchor {
			return fmt.Errorf("invalid rewind coverage identity")
		}
		rootID := ""
		rootPathByID := make(map[string]string, len(p.Roots))
		for _, root := range p.Roots {
			cleanPath := filepath.Clean(root.Path)
			rootPathByID[root.ID] = cleanPath
			if cleanPath == filepath.Clean(man.ProjectDir) {
				rootID = root.ID
			}
		}
		resolveDir := func(entryRoot string, explicitRoot bool) (string, bool) {
			if entryRoot != "" {
				if dir, ok := rootPathByID[entryRoot]; ok {
					return dir, true
				}
				if explicitRoot {
					return "", false
				}
			}
			if !explicitRoot && man.ProjectDir != "" {
				return filepath.Clean(man.ProjectDir), true
			}
			return "", false
		}
		issue := func(root, path, code string) {
			issues = append(issues, sourceledger.RewindIssue{RootID: root, Path: path, Code: code})
		}
		if man.BlueprintPath != "" {
			issue(rootID, man.BlueprintPath, "workflow_binding_changed")
		}
		if man.Truncated {
			issue(rootID, "", "capture_incomplete")
		}
		for _, rawSkipped := range man.Skipped {
			skippedRoot, skippedPath := parseEntryKey(rawSkipped, "", "")
			explicitRoot := skippedRoot != ""
			if skippedRoot == "" {
				skippedRoot = rootID
			}
			skippedDir, ok := resolveDir(skippedRoot, explicitRoot)
			if !ok {
				issue(skippedRoot, skippedPath, "workspace_unavailable")
				continue
			}
			if !rewindCoversPath(op, skippedDir, skippedPath) {
				issue(skippedRoot, skippedPath, "unrecorded_change")
			}
		}
		for key, entry := range man.Paths {
			// Entries recorded with root identity attribute directly; legacy
			// manifests fall back to the manifest's project directory match.
			entryRoot, path := parseEntryKey(key, entry.RootID, entry.Path)
			explicitRoot := entryRoot != ""
			if entryRoot == "" {
				entryRoot = rootID
			}
			if entryRoot == "" {
				issue("", path, "workspace_unavailable")
				continue
			}
			entryDir, ok := resolveDir(entryRoot, explicitRoot)
			if !ok {
				issue(entryRoot, path, "workspace_unavailable")
				continue
			}
			if rewindCoversPath(op, entryDir, path) {
				// The pre-image retains permissions for a deleted file.
				for i := range op.Files {
					f := &op.Files[i]
					if f.Expected.State == api.SourceVersionStateAbsent && filepath.Clean(f.RootPath) == entryDir && f.Target.Path == path && f.Target.SHA256 == entry.SHA256 {
						f.Mode = entry.Mode
					}
				}
				continue
			}
			if !checkpointPathUnchanged(entryDir, path, entry) {
				issue(entryRoot, path, "unrecorded_change")
			}
		}
	}
	if len(issues) > 0 {
		return &sourceledger.RewindBlockedError{Issues: issues}
	}
	return nil
}

func rewindCoversPath(op *sourcerewind.Operation, root, path string) bool {
	for _, f := range slices.Concat(op.Files, op.Settled) {
		if filepath.Clean(f.RootPath) == filepath.Clean(root) && (f.Expected.Path == path || f.Target.Path == path) {
			return true
		}
	}
	return false
}

func checkpointPathUnchanged(root, path string, entry PathEntry) bool {
	if !filepath.IsLocal(path) || path == "." {
		return false
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return false
	}
	defer func() { _ = dir.Close() }()
	info, err := dir.Lstat(path)
	if entry.Op == OpAbsent {
		return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
	}
	if err != nil || !info.Mode().IsRegular() || entry.Op != OpSnapshot {
		return false
	}
	file, err := dir.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = file.Close() }()
	raw, err := io.ReadAll(io.LimitReader(file, entry.Size+1))
	return err == nil && int64(len(raw)) == entry.Size && sourceblob.ContentSHA(raw) == entry.SHA256
}
