package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/workerplacement"
	"github.com/lycaon/lycaon/internal/workspace"
)

type branchCapture struct {
	all   bool
	roots map[string]bool
	// mounts are branches whose files are only readable through a mount, which a copy taken at
	// start does not have. storage is where those mounts keep their workers' changes.
	mounts  map[string]bool
	storage map[string]bool
}

// everyBranch selects all that a copy of the whole state folder holds of its worker branches.
func everyBranch(configDir string) (branchCapture, error) {
	capture := branchCapture{all: true, roots: map[string]bool{}, mounts: map[string]bool{}, storage: map[string]bool{}}
	metaDirs, err := branchMetaDirs(filepath.Join(configDir, enginepaths.WorkerBranchesDirName))
	if err != nil {
		return capture, err
	}
	for _, metaDir := range metaDirs {
		meta, err := workspace.LoadJobMeta(metaDir)
		// Only a record that names a mount changes what is copied.
		if err != nil || meta.PreparationKind != adapter.PreparationMounted {
			continue
		}
		rel, err := filepath.Rel(configDir, strings.TrimSuffix(metaDir, enginepaths.JobMetaDirSuffix))
		if err != nil {
			return capture, err
		}
		capture.mounts[filepath.ToSlash(rel)] = true
		if meta.JournalPath == "" {
			continue
		}
		if rel, err = filepath.Rel(configDir, filepath.Dir(meta.JournalPath)); err == nil && mountStorageRoot(filepath.ToSlash(rel)) == filepath.ToSlash(rel) {
			capture.storage[filepath.ToSlash(rel)] = true
		}
	}
	return capture, nil
}

// branchMetaDirs lists the record folder of every branch under branches without looking into a tree.
func branchMetaDirs(branches string) ([]string, error) {
	projects, err := os.ReadDir(branches)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var metaDirs []string
	for _, project := range projects {
		if !project.IsDir() || !isLowerHex16(project.Name()) {
			continue
		}
		entries, err := os.ReadDir(filepath.Join(branches, project.Name()))
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if entry.IsDir() && enginepaths.IsJobMetaDirName(entry.Name()) {
				metaDirs = append(metaDirs, filepath.Join(branches, project.Name(), entry.Name()))
			}
		}
	}
	return metaDirs, nil
}

// mountStorageRoot names the private storage of a mounted view that rel lies in: beside the branch
// for the view a claim prepared, and among the runtime files for one that recovery rebuilt.
func mountStorageRoot(rel string) string {
	if rel != filepath.ToSlash(filepath.Clean(rel)) {
		return ""
	}
	parts := strings.Split(rel, "/")
	if len(parts) < 4 || parts[0] != enginepaths.WorkerBranchesDirName {
		return ""
	}
	beside := isLowerHex16(parts[1]) && enginepaths.IsJobMetaDirName(parts[2]) && parts[2] != enginepaths.JobMetaDirSuffix && parts[3] == "backing"
	rebuilt := parts[1] == ".adapter" && isLowerHex16(parts[2]) && strings.HasSuffix(parts[3], ".backing") && parts[3] != ".backing"
	if !beside && !rebuilt {
		return ""
	}
	return strings.Join(parts[:4], "/")
}

// unsealedBranch is a worker branch a job without a captured overlay names.
type unsealedBranch struct {
	root string
	// incomplete means a round on the branch has not completed. Its work may be
	// only in the tree, since a published checkpoint may belong to an earlier
	// round. Failed and canceled count: the store does not say what they published.
	incomplete bool
}

func unsealedBranches(ctx context.Context, database db.DBTX) ([]unsealedBranch, error) {
	rows, err := database.QueryContext(ctx, `
		SELECT workspace_relpath, MAX(status != 'complete') FROM worker_jobs
		WHERE workspace_relpath IS NOT NULL AND workspace_relpath != ''
		  AND (workspace_overlay_id IS NULL OR workspace_overlay_id = '')
		GROUP BY workspace_relpath`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var branches []unsealedBranch
	for rows.Next() {
		var branch unsealedBranch
		if err := rows.Scan(&branch.root, &branch.incomplete); err != nil {
			return nil, err
		}
		if branchTreeRoot(branch.root) != branch.root {
			return nil, fmt.Errorf("invalid retained worker branch root")
		}
		branches = append(branches, branch)
	}
	return branches, rows.Err()
}

func unsealedBranchTrees(ctx context.Context, configDir string, database db.DBTX) (branchCapture, error) {
	ctx, closeClosureSession := ensureGitClosureSession(ctx)
	defer closeClosureSession()
	selection := branchCapture{roots: map[string]bool{}}
	branches, err := unsealedBranches(ctx, database)
	if err != nil {
		return selection, err
	}
	visitState := make(map[string]uint8)
	for _, branch := range branches {
		if configDir != "" {
			kept, err := branchTreeKept(configDir, branch.root)
			if err != nil {
				return selection, err
			}
			if !kept && branchDeclaresPublishedCheckpoint(configDir, branch.root) {
				continue
			}
			if !branch.incomplete && hasVerifiedPublishedCheckpointWithState(ctx, configDir, branch.root, visitState) {
				continue
			}
		}
		selection.roots[branch.root] = true
	}
	return selection, nil
}

func unsealedBranchTreesInFiles(ctx context.Context, configDir string, database db.DBTX, files map[string]archiveSource) (branchCapture, error) {
	ctx, closeClosureSession := ensureGitClosureSession(ctx)
	defer closeClosureSession()
	selection := branchCapture{roots: map[string]bool{}}
	branches, err := unsealedBranches(ctx, database)
	if err != nil {
		return selection, err
	}
	visitState := sessionFileVisitState(ctx)
	for _, branch := range branches {
		if configDir != "" {
			if cid := readBranchPublishedCheckpointIDInFiles(branch.root, files); cid != "" {
				kept, err := branchTreeKept(configDir, branch.root)
				if err != nil {
					return selection, err
				}
				if !kept || !branch.incomplete && verifyCheckpointChainInFiles(ctx, branch.root, cid, files, visitState) == nil {
					continue
				}
			}
		}
		selection.roots[branch.root] = true
	}
	return selection, nil
}

func readBranchPublishedCheckpointIDInFiles(branchRel string, files map[string]archiveSource) string {
	metaSrc, ok := files[branchRel+".meta/state.json"]
	if !ok || metaSrc.kind != fileKindRegular {
		return ""
	}
	raw, err := os.ReadFile(metaSrc.path)
	if err != nil {
		return ""
	}
	var meta workerCheckpointMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return ""
	}
	return strings.TrimSpace(meta.LastPublishedCheckpointID)
}

func branchTreeRoot(rel string) string {
	if rel != filepath.ToSlash(filepath.Clean(rel)) || strings.Contains(rel, "\\") {
		return ""
	}
	parts := strings.Split(rel, "/")
	if len(parts) < 3 || parts[0] != enginepaths.WorkerBranchesDirName || !workerMetadataPath(strings.Join(parts[:2], "/"), true) {
		return ""
	}
	if parts[2] == "" || parts[2] == "." || parts[2] == ".." || enginepaths.IsJobMetaDirName(parts[2]) {
		return ""
	}
	return strings.Join(parts[:3], "/")
}

// materializedBaseJobID names the branch whose exact base rel belongs to: an unsealed materialized worker's
// changes can only be derived again from its pristine tree and stat manifest, so they go with its tree.
func materializedBaseJobID(rel string) string {
	if rel != filepath.ToSlash(filepath.Clean(rel)) {
		return ""
	}
	parts := strings.Split(rel, "/")
	if len(parts) < 4 || parts[0] != enginepaths.WorkerBranchesDirName || !enginepaths.IsJobMetaDirName(parts[2]) ||
		parts[2] == enginepaths.JobMetaDirSuffix || !workerMetadataPath(strings.Join(parts[:2], "/"), true) {
		return ""
	}
	switch parts[3] {
	case "pristine", "stat-manifest":
		return strings.Join(append(parts[:2:2], strings.TrimSuffix(parts[2], enginepaths.JobMetaDirSuffix)), "/")
	}
	return ""
}

func (s branchCapture) includes(rel string, directory bool) bool {
	if rel == enginepaths.WorkerRecoveryDirName || strings.HasPrefix(rel, enginepaths.WorkerRecoveryDirName+"/") {
		return durableWorkerRecoveryPath(rel, directory)
	}
	if storage := mountStorageRoot(rel); storage != "" && s.storage[storage] {
		return true
	}
	if rel == enginepaths.WorkerBranchesDirName+"/.adapter" || strings.HasPrefix(rel, enginepaths.WorkerBranchesDirName+"/.adapter/") {
		return durableWorkerAdapterPath(rel, directory)
	}
	if workerMetadataPath(rel, directory) {
		return true
	}
	if jobID := materializedBaseJobID(rel); jobID != "" {
		return s.all || s.roots[jobID]
	}
	root := branchTreeRoot(rel)
	if root == "" {
		return false
	}
	if s.all {
		if s.roots != nil {
			s.roots[root] = true
		}
		return !s.mounts[root]
	}
	return s.roots[root]
}

func (s branchCapture) names() []string {
	roots := make([]string, 0, len(s.roots))
	for root := range s.roots {
		roots = append(roots, root)
	}
	sort.Strings(roots)
	return roots
}

// placedRoots lists selected trees that live in a placement folder on this device.
func (s branchCapture) placedRoots(dataDir string) (map[string]workerplacement.PlacedBranch, error) {
	placed := map[string]workerplacement.PlacedBranch{}
	for root := range s.roots {
		branch, ok, err := workerplacement.LookupBranch(dataDir, root)
		if err != nil {
			return nil, err
		}
		if ok {
			placed[root] = branch
		}
	}
	return placed, nil
}

// collectPlacedBranchTrees adds placed unsealed trees, with the base their changes are derived
// from, under their logical address, where restore expects them.
func collectPlacedBranchTrees(ctx context.Context, dataDir string, files map[string]archiveSource, branches branchCapture, entryLimit int) error {
	placed, err := branches.placedRoots(dataDir)
	if err != nil {
		return err
	}
	for root, branch := range placed {
		// A placement folder mirrors the state folder below its own root.
		for _, dir := range []string{root, root + enginepaths.JobMetaDirSuffix} {
			if err := collectDurableDir(ctx, branch.Folder.Path, dir, files, branches, entryLimit); err != nil {
				return err
			}
		}
	}
	return nil
}

// withoutPlaced drops trees outside the state folder. A store upgrade neither
// changes nor needs them, so an absent volume must not stop one.
func (s branchCapture) withoutPlaced(dataDir string) (branchCapture, error) {
	placed, err := s.placedRoots(dataDir)
	if err != nil {
		return s, err
	}
	for root := range placed {
		delete(s.roots, root)
	}
	return s, nil
}

func (s branchCapture) verifyPresent(dataDir string) error {
	placed, err := s.placedRoots(dataDir)
	if err != nil {
		return err
	}
	for root := range s.roots {
		physical := filepath.Join(dataDir, filepath.FromSlash(root))
		if branch, ok := placed[root]; ok {
			if !branch.Available {
				return &VolumeUnavailableError{Volume: branch.Folder.VolumeRoot}
			}
			physical = branch.Root
		}
		info, err := os.Lstat(physical)
		if err != nil {
			return fmt.Errorf("%w: retained worker tree %s: %w", ErrCaptureIncomplete, root, err)
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: retained worker tree is not a directory", ErrCaptureIncomplete)
		}
	}
	return nil
}

func validateBranchTreeList(trees []string) error {
	seen := map[string]bool{}
	for _, root := range trees {
		if branchTreeRoot(root) != root || seen[root] {
			return &InvalidError{Detail: "invalid or duplicate retained worker tree"}
		}
		seen[root] = true
	}
	return nil
}

func restorableArchivePath(rel string, trees []string) bool {
	if RestorableRelPath(rel) {
		return true
	}
	root := branchTreeRoot(rel)
	if root == "" || rel == root {
		return false
	}
	for _, tree := range trees {
		if root == tree {
			return true
		}
	}
	return false
}

// validateRequiredBranchTrees requires every unsealed tree that no published checkpoint under
// capturedDir rebuilds. A tree absent from the manifest is accepted only when this device's registry,
// under configDir, places it outside the state folder, as an upgrade recovery point leaves it.
func validateRequiredBranchTrees(ctx context.Context, capturedDir string, database db.DBTX, manifest Manifest, configDir string) error {
	required, err := unsealedBranchTrees(ctx, capturedDir, database)
	if err != nil {
		return err
	}
	for _, root := range manifest.RetainedBranchTrees {
		delete(required.roots, root)
	}
	if required, err = required.withoutPlaced(configDir); err != nil {
		return err
	}
	if len(required.roots) != 0 {
		return &InvalidError{Detail: "archive omits an unsealed worker tree"}
	}
	return nil
}

// captureEveryTree is the rule for a full backup, which carries every retained tree.
func captureEveryTree(string) bool { return false }

// placedOnDevice reports a tree this device's registry keeps outside the state folder. A store
// upgrade and its recovery point leave such a tree where it is.
func placedOnDevice(dataDir string) func(root string) bool {
	return func(root string) bool {
		physical, err := workerplacement.PhysicalFromLogical(dataDir, root)
		return err == nil && physical != filepath.Join(dataDir, filepath.FromSlash(root))
	}
}
