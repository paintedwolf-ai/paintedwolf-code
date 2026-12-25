package workspacebaseline

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
)

const branchSourceSnapshotFile = "source-snapshot.json"

// SourceKey identifies one file within a project root.
type SourceKey struct {
	RootID   string
	ScopeRel string
}

// SourceSnapshot is one consistent, indexed trunk snapshot of exact ledger
// identities captured before a worker branch is created or refreshed.
type SourceSnapshot struct {
	anchors map[SourceKey]SourceVersionAnchor
}

// Lookup returns the exact trunk ledger anchor recorded for (rootID, scopeRel)
// in this snapshot.
func (s *SourceSnapshot) Lookup(rootID, scopeRel string) (SourceVersionAnchor, bool) {
	if s == nil || len(s.anchors) == 0 {
		return SourceVersionAnchor{}, false
	}
	a, ok := s.anchors[SourceKey{RootID: rootID, ScopeRel: scopeRel}]
	return a, ok
}

// CaptureTrunkSnapshot reads one consistent, indexed trunk snapshot of all
// live content files for projectID in a single read-only SQLite transaction.
// It must be called before branch creation or authorized refresh so concurrent
// trunk writes during branch copy or baseline walk cannot alter lineage.
func (s *Store) CaptureTrunkSnapshot(ctx context.Context, projectID string) (*SourceSnapshot, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return nil, nil
	}
	tx, err := db.BeginReadSnapshot(ctx, s.db)
	if err != nil {
		return nil, fmt.Errorf("begin trunk snapshot tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
		SELECT h.root_id, v.path, h.file_id, h.version_id, v.content_sha256
		FROM source_head_entries h
		JOIN source_versions v ON v.id = h.version_id
		WHERE h.project_id = ?
		  AND h.branch_id = ''
		  AND h.state = 'content'
		  AND v.state = 'content'
	`, projectID)
	if err != nil {
		return nil, fmt.Errorf("query trunk snapshot: %w", err)
	}
	defer func() { _ = rows.Close() }()

	anchors := make(map[SourceKey]SourceVersionAnchor)
	for rows.Next() {
		var rootID, path string
		var anchor SourceVersionAnchor
		if err := rows.Scan(&rootID, &path, &anchor.FileID, &anchor.VersionID, &anchor.SHA256); err != nil {
			return nil, fmt.Errorf("scan trunk snapshot: %w", err)
		}
		if rootID == "" || path == "" || anchor.FileID == "" || anchor.VersionID == "" || anchor.SHA256 == "" {
			continue
		}
		anchors[SourceKey{RootID: rootID, ScopeRel: path}] = anchor
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate trunk snapshot: %w", err)
	}
	return &SourceSnapshot{anchors: anchors}, nil
}

type persistedSourceSnapshot struct {
	Version int                        `json:"version"`
	Entries []persistedSnapshotAnchors `json:"entries"`
}

type persistedSnapshotAnchors struct {
	RootID    string `json:"root_id"`
	ScopeRel  string `json:"scope_rel"`
	FileID    string `json:"file_id"`
	VersionID string `json:"version_id"`
	SHA256    string `json:"sha256"`
}

// SaveBranchSourceSnapshot persists snap into the branch's host-owned metadata
// directory (outside the worker sandbox) so branch reclaims and restarts reuse
// the original creation/refresh snapshot rather than re-querying trunk.
// When snap is nil (for example a stacked/checkpoint branch with no provable
// trunk lineage), any stale snapshot file is removed so reads withhold.
func SaveBranchSourceSnapshot(branchRoot string, snap *SourceSnapshot) error {
	clean := filepath.Clean(strings.TrimSpace(branchRoot))
	if clean == "" || clean == "." {
		return nil
	}
	metaDir := enginepaths.MetaDirForBranchRoot(clean)
	if snap == nil {
		err := os.Remove(filepath.Join(metaDir, branchSourceSnapshotFile))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(metaDir, 0o700); err != nil {
		return fmt.Errorf("create branch metadata dir: %w", err)
	}
	doc := persistedSourceSnapshot{
		Version: 1,
		Entries: make([]persistedSnapshotAnchors, 0, len(snap.anchors)),
	}
	for k, v := range snap.anchors {
		doc.Entries = append(doc.Entries, persistedSnapshotAnchors{
			RootID:    k.RootID,
			ScopeRel:  k.ScopeRel,
			FileID:    v.FileID,
			VersionID: v.VersionID,
			SHA256:    v.SHA256,
		})
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("encode branch source snapshot: %w", err)
	}
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: metaDir, Rel: branchSourceSnapshotFile},
		Source:   bytes.NewReader(raw),
		Mode:     0o400,
		DirMode:  0o700,
	})
	if err != nil {
		return fmt.Errorf("save branch source snapshot: %w", err)
	}
	return nil
}

// LoadBranchSourceSnapshot loads the source snapshot preserved for branchRoot.
// Returns (nil, false, nil) when no snapshot was bound (e.g., checkpoint branch).
func LoadBranchSourceSnapshot(branchRoot string) (*SourceSnapshot, bool, error) {
	clean := filepath.Clean(strings.TrimSpace(branchRoot))
	if clean == "" || clean == "." {
		return nil, false, nil
	}
	metaDir := enginepaths.MetaDirForBranchRoot(clean)
	raw, err := os.ReadFile(filepath.Join(metaDir, branchSourceSnapshotFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read branch source snapshot: %w", err)
	}
	var doc persistedSourceSnapshot
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, false, fmt.Errorf("decode branch source snapshot: %w", err)
	}
	if doc.Version != 1 {
		return nil, false, fmt.Errorf("unsupported branch source snapshot version %d", doc.Version)
	}
	anchors := make(map[SourceKey]SourceVersionAnchor, len(doc.Entries))
	for _, e := range doc.Entries {
		if e.RootID == "" || e.ScopeRel == "" || e.FileID == "" || e.VersionID == "" || e.SHA256 == "" {
			continue
		}
		anchors[SourceKey{RootID: e.RootID, ScopeRel: e.ScopeRel}] = SourceVersionAnchor{
			FileID:    e.FileID,
			VersionID: e.VersionID,
			SHA256:    e.SHA256,
		}
	}
	return &SourceSnapshot{anchors: anchors}, true, nil
}
