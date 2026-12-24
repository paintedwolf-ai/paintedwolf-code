package session

import (
	"errors"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/oswalk"
	"github.com/lycaon/lycaon/internal/sandbox"
)

// WorkspaceFileFingerprint records one baseline file.
type WorkspaceFileFingerprint struct {
	Size      int64 `json:"size"`
	MtimeNano int64 `json:"mtime_ns"`
}

// SnapshotWorkspace fingerprints a project tree. It fails if any part of the tree cannot be read.
func SnapshotWorkspace(projectDir string) (map[string]WorkspaceFileFingerprint, error) {
	out := make(map[string]WorkspaceFileFingerprint)
	projectDir = strings.TrimSpace(projectDir)
	if projectDir == "" {
		return out, nil
	}
	if err := walkSnapshotDir(projectDir, out); err != nil {
		return nil, err
	}
	return out, nil
}

// DiffWorkspaceSnapshot returns repo-relative paths that changed since baseline.
func DiffWorkspaceSnapshot(projectDir string, baseline map[string]WorkspaceFileFingerprint) ([]string, error) {
	current, err := SnapshotWorkspace(projectDir)
	if err != nil {
		return nil, err
	}
	return diffWorkspaceSnapshots(baseline, current), nil
}

func diffWorkspaceSnapshots(baseline, current map[string]WorkspaceFileFingerprint) []string {
	seen := map[string]struct{}{}
	var changed []string
	add := func(rel string) {
		if _, dup := seen[rel]; dup {
			return
		}
		seen[rel] = struct{}{}
		changed = append(changed, rel)
	}
	for rel, before := range baseline {
		after, ok := current[rel]
		if ok && after.Size == before.Size && after.MtimeNano == before.MtimeNano {
			continue
		}
		add(rel)
	}
	for rel := range current {
		if _, ok := baseline[rel]; ok {
			continue
		}
		add(rel)
	}
	sort.Strings(changed)
	return changed
}

// walkSnapshotDir leaves out only what is gone: a tree without its unreadable
// parts would compare as if nothing had changed there.
func walkSnapshotDir(projectDir string, out map[string]WorkspaceFileFingerprint) error {
	return filepath.WalkDir(projectDir, func(walked string, d fs.DirEntry, walkErr error) error {
		if errors.Is(walkErr, fs.ErrNotExist) {
			return oswalk.Skip(walkErr)
		}
		if walkErr != nil {
			return walkErr
		}
		if walked == projectDir {
			return nil
		}
		rel, err := filepath.Rel(projectDir, walked)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		if d.IsDir() {
			if sandbox.ShouldSkipDir(relSlash, d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if sandbox.IsGitlinkDirEntry(d.Name(), walked, d) {
			return nil
		}
		info, err := d.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return oswalk.Skip(err)
		}
		if err != nil {
			return err
		}
		recordFingerprint(out, relSlash, info)
		return nil
	})
}
func recordFingerprint(out map[string]WorkspaceFileFingerprint, rel string, info fs.FileInfo) {
	rel = strings.TrimSpace(filepath.ToSlash(rel))
	if rel == "" || info == nil || info.IsDir() {
		return
	}
	fp := WorkspaceFileFingerprint{
		Size:      info.Size(),
		MtimeNano: info.ModTime().UTC().UnixNano(),
	}

	out[rel] = fp
}
