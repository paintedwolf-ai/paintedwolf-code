package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/workerplacement"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

type branchCapture struct {
	all         bool
	recordsOnly bool
	pinned      bool
	roots       map[string]bool
	// unfinished marks the roots with a round that has not completed. A published checkpoint of such a
	// root can belong to an earlier round.
	unfinished map[string]bool
	placed     map[string]string
	copies     map[string]bool
}

func retainedBranches(ctx context.Context, database db.DBTX) (branchCapture, error) {
	selection := branchCapture{roots: map[string]bool{}, unfinished: map[string]bool{}}
	rows, err := database.QueryContext(ctx, `
		SELECT workspace_relpath, MAX(status != ?) FROM worker_jobs
		WHERE workspace_relpath IS NOT NULL AND workspace_relpath != '' AND (workspace_overlay_id IS NULL OR workspace_overlay_id = '')
		GROUP BY workspace_relpath`, string(api.WorkerStatusComplete))
	if err != nil {
		return selection, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var root string
		var unfinished bool
		if err := rows.Scan(&root, &unfinished); err != nil {
			return selection, err
		}
		if branchTreeRoot(root) != root {
			return selection, fmt.Errorf("invalid retained worker branch root")
		}
		selection.roots[root] = true
		if unfinished {
			selection.unfinished[root] = true
		}
	}
	return selection, rows.Err()
}

func unsealedBranchTrees(ctx context.Context, configDir string, database db.DBTX) (branchCapture, error) {
	ctx, closeClosureSession := ensureGitClosureSession(ctx)
	defer closeClosureSession()
	selection, err := retainedBranches(ctx, database)
	if err != nil || configDir == "" {
		return selection, err
	}
	visitState := make(map[string]uint8)
	for root := range selection.roots {
		sealed, err := hasVerifiedPublishedCheckpointWithState(ctx, configDir, root, visitState)
		if err == nil && !sealed && !branchTreeExistsOnDisk(configDir, root) {
			sealed, err = branchDeclaresPublishedCheckpoint(ctx, configDir, root)
		}
		if err != nil {
			return selection, fmt.Errorf("verify published checkpoint for worker %s: %w", root, err)
		}
		if sealed {
			delete(selection.roots, root)
		}
	}
	return selection, nil
}

// publishMountedRounds brings the checkpoint of every mounted folder up to its unfinished round. The
// folder's files are in no tree the archive could copy.
func publishMountedRounds(ctx context.Context, dataDir string, database db.DBTX) error {
	branches, err := retainedBranches(ctx, database)
	if err != nil {
		return err
	}
	for root := range branches.unfinished {
		physical, err := workerplacement.PhysicalFromLogical(dataDir, root)
		if err != nil {
			return err
		}
		if _, published, err := workspace.ReadBranchCheckpoint(physical); err != nil || published == "" {
			// pinBranchRecords reports a record it cannot read.
			continue
		}
		if err := workspace.PublishServedMount(ctx, dataDir, physical); err != nil {
			return fmt.Errorf("save the unfinished round of %s: %w", root, err)
		}
	}
	return nil
}

// Pin the actual record, including a placed worker's publication, before
// listing any checkpoint objects. Publication can continue during capture.
func pinBranchRecords(ctx context.Context, dataDir, tmpDir string, database db.DBTX, files map[string]archiveSource) (branchCapture, error) {
	branches, err := retainedBranches(ctx, database)
	if err != nil {
		return branches, err
	}
	branches.placed, err = branches.placedRoots(dataDir)
	if err != nil {
		return branches, err
	}
	records := map[string]archiveSource{}
	if err := collectDurableDir(ctx, dataDir, enginepaths.WorkerBranchesDirName, records, branchCapture{recordsOnly: true, placed: branches.placed}, maxArchiveEntries); err != nil {
		return branches, err
	}
	if err := branches.collectPlaced(ctx, dataDir, records, true, maxArchiveEntries); err != nil {
		return branches, err
	}
	branches.pinned = true
	branches.copies = make(map[string]bool)
	if len(files)+len(records) >= maxArchiveEntries {
		return branches, fmt.Errorf("archive contains too many entries")
	}
	if err := pinWorkerRecoveryClosure(ctx, tmpDir, records); err != nil {
		return branches, err
	}
	maps.Copy(files, records)
	return branches, nil
}

// selectUnsealed keeps the trees that hold what no published checkpoint does, with the base records
// their changes are derived from.
func (s branchCapture) selectUnsealed(ctx context.Context, dataDir string, files map[string]archiveSource) error {
	visitState := sessionFileVisitState(ctx)
	for root := range s.roots {
		rel := root + enginepaths.JobMetaDirSuffix + "/" + enginepaths.WorkerRecord.Name()
		src, ok := files[rel]
		if !ok || src.kind != fileKindRegular {
			return fmt.Errorf("missing worker layout: %s", rel)
		}
		raw, err := os.ReadFile(src.path)
		if err != nil {
			return err
		}
		var meta workspace.JobMeta
		if err := json.Unmarshal(raw, &meta); err != nil {
			return fmt.Errorf("worker layout %s: %w", rel, err)
		}
		if cid := strings.TrimSpace(meta.LastPublishedCheckpointID); cid != "" {
			if err := verifyCheckpointChainInFiles(ctx, root, cid, files, visitState); err != nil {
				return err
			}
			newer, err := s.treeHoldsMore(dataDir, root, meta)
			if err != nil {
				return err
			}
			if !newer {
				delete(s.roots, root)
				continue
			}
		}
		if meta.RequiresCopyBase() {
			s.copies[root] = true
		}
	}
	return nil
}

// treeHoldsMore reports a folder whose files can be newer than its published checkpoint. A mounted
// folder's checkpoint is brought up to date first, and its work is saved when the mount goes.
func (s branchCapture) treeHoldsMore(dataDir, root string, meta workspace.JobMeta) (bool, error) {
	if !s.unfinished[root] || meta.PreparationKind == adapter.PreparationMounted {
		return false, nil
	}
	_, err := os.Lstat(s.physical(dataDir, root))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (s branchCapture) physical(dataDir, root string) string {
	if placed := s.placed[root]; placed != "" {
		return placed
	}
	return filepath.Join(dataDir, filepath.FromSlash(root))
}

func branchTreeRoot(rel string) string {
	parts := strings.Split(rel, "/")
	if len(parts) < 3 || parts[0] != enginepaths.WorkerBranchesDirName || !workerMetadataPath(strings.Join(parts[:2], "/"), true) {
		return ""
	}
	if parts[2] == "" || parts[2] == "." || parts[2] == ".." || !utf8.ValidString(parts[2]) || strings.Contains(parts[2], "\\") || enginepaths.IsJobMetaDirName(parts[2]) {
		return ""
	}
	return strings.Join(parts[:3], "/")
}

// splitWorkerMetadataPath splits a cleaned path beneath a worker's .meta
// directory into its branch root ("worker-branches/<hex>/<job>"), top-level
// metadata entry name, and remaining path inside that entry.
func splitWorkerMetadataPath(rel string) (branch, record, rest string, ok bool) {
	if rel != filepath.ToSlash(filepath.Clean(rel)) {
		return "", "", "", false
	}
	parts := strings.Split(rel, "/")
	if len(parts) < 4 || parts[0] != enginepaths.WorkerBranchesDirName || !enginepaths.IsJobMetaDirName(parts[2]) ||
		parts[2] == enginepaths.JobMetaDirSuffix || !workerMetadataPath(strings.Join(parts[:2], "/"), true) {
		return "", "", "", false
	}
	jobID := strings.TrimSuffix(parts[2], enginepaths.JobMetaDirSuffix)
	if jobID == "" || jobID == "." || jobID == ".." || !utf8.ValidString(jobID) || strings.Contains(jobID, "\\") {
		return "", "", "", false
	}
	branch = strings.Join([]string{parts[0], parts[1], jobID}, "/")
	record = parts[3]
	if len(parts) > 4 {
		rest = strings.Join(parts[4:], "/")
	}
	return branch, record, rest, true
}

// retainedTreeRoot returns the tree root that rel belongs to when rel is
// beneath a worker's working tree or its comparison copy (pristine). Other
// metadata directories are excluded.
func retainedTreeRoot(rel string) string {
	if root := branchTreeRoot(rel); root != "" {
		return root
	}
	branch, record, rest, ok := splitWorkerMetadataPath(rel)
	if !ok || record != enginepaths.WorkerPristine.Name() || rest == "" {
		return ""
	}
	return branch + enginepaths.JobMetaDirSuffix + "/" + record
}

// requiredCopyDirs returns the directories a copied worker branch must have on
// disk even when empty (such as pristine for an empty project).
func requiredCopyDirs(branchRoot string) []string {
	var dirs []string
	for part, directory := range enginepaths.CopyRecords {
		if directory {
			dirs = append(dirs, branchRoot+enginepaths.JobMetaDirSuffix+"/"+part.Name())
		}
	}
	sort.Strings(dirs)
	return dirs
}

// requiredRetainedDirs returns every directory that must exist for the
// retained worker trees: each working tree root, plus required copy directories
// for any retained tree whose recorded layout requires a copy base.
// Undecodable layout files are ignored here so leftover folders do not block
// recovery; job-referenced layouts are validated strictly in
// validateWorkerCheckpoints.
func requiredRetainedDirs(trees []string, layoutPath func(rel string) (string, bool)) ([]string, error) {
	dirs := make([]string, 0, len(trees))
	for _, root := range trees {
		dirs = append(dirs, root)
		layoutRel := root + enginepaths.JobMetaDirSuffix + "/" + enginepaths.WorkerRecord.Name()
		path, ok := layoutPath(layoutRel)
		if !ok {
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read worker layout %s: %w", layoutRel, err)
		}
		var meta workspace.JobMeta
		if err := json.Unmarshal(raw, &meta); err != nil {
			continue
		}
		if meta.RequiresCopyBase() {
			dirs = append(dirs, requiredCopyDirs(root)...)
		}
	}
	return dirs, nil
}

// materializedBaseJobID names the branch whose exact base rel belongs to: an unsealed materialized worker's
// changes can only be derived again from its pristine tree and stat manifest, so they go with its tree.
func materializedBaseJobID(rel string, directory bool) string {
	branch, record, rest, ok := splitWorkerMetadataPath(rel)
	if !ok {
		return ""
	}
	if part, ok := enginepaths.WorkerMetadataAt(record, directory || rest != ""); ok && part.Capture() == enginepaths.WorkerWithTree {
		return branch
	}
	return ""
}

func (s branchCapture) includes(rel string, directory bool) bool {
	if directory && len(s.placed) != 0 && s.placed[strings.TrimSuffix(rel, enginepaths.JobMetaDirSuffix)] != "" {
		return false
	}
	if s.recordsOnly {
		return workerMetadataPath(rel, directory)
	}
	if s.pinned && !directory && strings.HasPrefix(rel, enginepaths.WorkerBranchesDirName+"/") && workerMetadataPath(rel, false) {
		return false
	}
	if rel == enginepaths.WorkerRecoveryDirName || strings.HasPrefix(rel, enginepaths.WorkerRecoveryDirName+"/") {
		return durableWorkerRecoveryPath(rel, directory)
	}
	if rel == enginepaths.WorkerBranchesDirName+"/.adapter" || strings.HasPrefix(rel, enginepaths.WorkerBranchesDirName+"/.adapter/") {
		return durableWorkerAdapterPath(rel, directory)
	}
	if workerMetadataPath(rel, directory) {
		return true
	}
	if jobID := materializedBaseJobID(rel, directory); jobID != "" {
		return s.all || s.roots[jobID]
	}
	root := branchTreeRoot(rel)
	if root == "" || (rel == root && !directory) {
		return false
	}
	if s.all {
		if s.roots != nil {
			s.roots[root] = true
		}
		return true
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

func requireCaptureVolume(dataDir, physical string) error {
	available, err := workerplacement.BranchAvailable(dataDir, physical)
	if err != nil {
		return err
	}
	if !available {
		return fmt.Errorf("%w: retained worker tree %s is unavailable", ErrCaptureIncomplete, physical)
	}
	return nil
}

// placedRoots lists selected trees that live in a placement folder on this device.
func (s branchCapture) placedRoots(dataDir string) (map[string]string, error) {
	placed := map[string]string{}
	for root := range s.roots {
		physical, err := workerplacement.PhysicalFromLogical(dataDir, root)
		if err != nil {
			return nil, err
		}
		if physical != filepath.Join(dataDir, filepath.FromSlash(root)) {
			placed[root] = physical
		}
	}
	return placed, nil
}

func (s branchCapture) collectPlaced(ctx context.Context, dataDir string, files map[string]archiveSource, recordsOnly bool, entryLimit int) error {
	selection := branchCapture{roots: s.roots, recordsOnly: recordsOnly, pinned: !recordsOnly}
	for root, physical := range s.placed {
		if !s.roots[root] {
			continue
		}
		if err := requireCaptureVolume(dataDir, physical); err != nil {
			return err
		}
		base := enginepaths.WorkerPlacementFolderOf(physical)
		if base == "" || filepath.Join(base, filepath.FromSlash(root)) != physical {
			return fmt.Errorf("%w: invalid placement for %s", ErrCaptureIncomplete, root)
		}
		if err := collectDurableDir(ctx, base, root+enginepaths.JobMetaDirSuffix, files, selection, entryLimit); err != nil {
			return err
		}
		if !recordsOnly {
			if err := collectDurableDir(ctx, base, root, files, selection, entryLimit); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s branchCapture) verifyCopyRecords(dataDir string, files map[string]archiveSource) error {
	for root := range s.copies {
		physical := s.physical(dataDir, root)
		for _, dirRel := range requiredCopyDirs(root) {
			name := strings.TrimPrefix(dirRel, root+enginepaths.JobMetaDirSuffix+"/")
			info, err := os.Lstat(filepath.Join(enginepaths.MetaDirForBranchRoot(physical), name))
			if err != nil {
				return fmt.Errorf("%w: %s: %w", ErrCaptureIncomplete, dirRel, err)
			}
			if !info.IsDir() {
				return fmt.Errorf("%w: expected directory %s", ErrCaptureIncomplete, dirRel)
			}
		}
		for part, directory := range enginepaths.CopyRecords {
			if directory {
				continue
			}
			rel := root + enginepaths.JobMetaDirSuffix + "/" + part.Name()
			if src, ok := files[rel]; !ok || src.kind != fileKindRegular {
				return fmt.Errorf("%w: missing worker record %s", ErrCaptureIncomplete, rel)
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
	for root := range s.roots {
		physical := s.physical(dataDir, root)
		if err := requireCaptureVolume(dataDir, physical); err != nil {
			return err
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
	if _, ok := storableArchivePath(rel); !ok {
		return false
	}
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
