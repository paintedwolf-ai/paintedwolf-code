package backup

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
)

type workerCheckpointMeta struct {
	LastPublishedCheckpointID string   `json:"last_published_checkpoint_id"`
	CheckpointStoreDir        string   `json:"checkpoint_store_dir"`
	ParentCheckpointIDs       []string `json:"parent_checkpoint_ids"`
}

func branchTreeExistsOnDisk(configDir, branchRel string) bool {
	info, err := os.Lstat(filepath.Join(configDir, filepath.FromSlash(branchRel)))
	return err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0
}

func readWorkerCheckpointMetaOnDisk(ctx context.Context, configDir, branchRel string) (workerCheckpointMeta, bool, error) {
	if err := ctx.Err(); err != nil {
		return workerCheckpointMeta{}, false, err
	}
	metaPath := filepath.Join(configDir, filepath.FromSlash(branchRel+".meta/state.json"))
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return workerCheckpointMeta{}, false, nil
		}
		return workerCheckpointMeta{}, false, fmt.Errorf("read retained worker metadata %s: %w", branchRel, err)
	}
	var meta workerCheckpointMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return workerCheckpointMeta{}, false, &InvalidError{Detail: fmt.Sprintf("retained worker metadata is invalid: %s.meta/state.json", branchRel)}
	}
	return meta, true, nil
}

func branchDeclaresPublishedCheckpoint(ctx context.Context, configDir, branchRel string) (bool, error) {
	meta, ok, err := readWorkerCheckpointMetaOnDisk(ctx, configDir, branchRel)
	if err != nil {
		if errors.Is(err, ErrInvalid) {
			return false, nil
		}
		return false, err
	}
	return ok && strings.TrimSpace(meta.LastPublishedCheckpointID) != "", nil
}

func candidateCheckpointStoreDirsOnDisk(configDir string, declared string) []string {
	var out []string
	add := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return
		}
		dir = filepath.Clean(dir)
		for _, existing := range out {
			if existing == dir {
				return
			}
		}
		out = append(out, dir)
	}
	add(declared)
	if strings.TrimSpace(configDir) != "" {
		add(filepath.Join(configDir, enginepaths.WorkerRecoveryDirName, "checkpoints"))
	}
	return out
}

const (
	checkpointVisitUnseen   uint8 = 0
	checkpointVisitActive   uint8 = 1
	checkpointVisitVerified uint8 = 2
)

func hasVerifiedPublishedCheckpointWithState(ctx context.Context, configDir, branchRel string, visitState map[string]uint8) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("verify published checkpoint for worker %s: %w", branchRel, err)
	}
	ctx, closeClosureSession := ensureGitClosureSession(ctx)
	defer closeClosureSession()
	meta, ok, err := readWorkerCheckpointMetaOnDisk(ctx, configDir, branchRel)
	if err != nil {
		if errors.Is(err, ErrInvalid) {
			return false, nil
		}
		return false, fmt.Errorf("verify published checkpoint for worker %s: %w", branchRel, err)
	}
	if !ok || strings.TrimSpace(meta.LastPublishedCheckpointID) == "" {
		return false, nil
	}
	for _, storeDir := range candidateCheckpointStoreDirsOnDisk(configDir, meta.CheckpointStoreDir) {
		err := verifyCheckpointChainOnDisk(ctx, configDir, branchRel, storeDir, meta.LastPublishedCheckpointID, visitState)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, ErrInvalid) {
			return false, fmt.Errorf("verify published checkpoint for worker %s: %w", branchRel, err)
		}
	}
	return false, nil
}

func canonicalStoreIdentityOnDisk(configDir, storeDir string) string {
	cleanCfg := filepath.Clean(configDir)
	if realCfg, err := filepath.EvalSymlinks(cleanCfg); err == nil {
		cleanCfg = realCfg
	}
	cleanStore := filepath.Clean(storeDir)
	if realStore, err := filepath.EvalSymlinks(cleanStore); err == nil {
		cleanStore = realStore
	}
	return cleanCfg + "\x00" + cleanStore
}

func verifyCheckpointChainOnDisk(ctx context.Context, configDir, branchRel, storeDir, checkpointID string, visitState map[string]uint8) error {
	ctx, closeClosureSession := ensureGitClosureSession(ctx)
	defer closeClosureSession()
	checkpointID = strings.TrimSpace(checkpointID)
	if checkpointID == "" {
		return &InvalidError{Detail: "empty checkpoint id"}
	}
	if visitState == nil {
		visitState = make(map[string]uint8)
	}
	visitKey := canonicalStoreIdentityOnDisk(configDir, storeDir) + "\x00" + branchProjKey(branchRel) + "\x00" + checkpointID
	switch visitState[visitKey] {
	case checkpointVisitActive:
		return &InvalidError{Detail: fmt.Sprintf("cyclic checkpoint ancestry detected at %s", checkpointID)}
	case checkpointVisitVerified:
		return nil
	}
	visitState[visitKey] = checkpointVisitActive

	m, err := readCheckpointManifestOnDisk(ctx, storeDir, checkpointID)
	if err != nil {
		delete(visitState, visitKey)
		return err
	}
	for _, entry := range m.Entries {
		if !entry.Deleted && entry.Kind == layeredfs.EntryRegular {
			if err := verifyBlobOnDisk(ctx, storeDir, entry.Final.SHA256, entry.Final.Size); err != nil {
				delete(visitState, visitKey)
				return err
			}
		}
		if entry.Base.Kind == layeredfs.EntryRegular && entry.Base.SHA256 != "" {
			if err := verifyBlobOnDisk(ctx, storeDir, entry.Base.SHA256, entry.Base.Size); err != nil {
				delete(visitState, visitKey)
				return err
			}
		}
		for _, cb := range entry.CandidateBases {
			if cb.Kind == layeredfs.EntryRegular && cb.SHA256 != "" {
				if err := verifyBlobOnDisk(ctx, storeDir, cb.SHA256, cb.Size); err != nil {
					delete(visitState, visitKey)
					return err
				}
			}
		}
	}
	if err := verifyCheckpointGitClosureOnDisk(ctx, configDir, branchRel, storeDir, checkpointID, m.PrivateGit); err != nil {
		delete(visitState, visitKey)
		return err
	}
	for _, parentID := range m.ParentCheckpoints {
		if err := verifyCheckpointChainOnDisk(ctx, configDir, branchRel, storeDir, parentID, visitState); err != nil {
			delete(visitState, visitKey)
			return err
		}
	}
	visitState[visitKey] = checkpointVisitVerified
	return nil
}

func readCheckpointManifestOnDisk(ctx context.Context, storeDir, checkpointID string) (checkpoint.Manifest, error) {
	if err := ctx.Err(); err != nil {
		return checkpoint.Manifest{}, err
	}
	raw, err := os.ReadFile(filepath.Join(storeDir, "checkpoints", checkpointID, "manifest.json"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return checkpoint.Manifest{}, &InvalidError{Detail: "retained worker checkpoint manifest is missing: " + checkpointID}
		}
		return checkpoint.Manifest{}, fmt.Errorf("read checkpoint manifest %s: %w", checkpointID, err)
	}
	var m checkpoint.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return checkpoint.Manifest{}, &InvalidError{Detail: "checkpoint manifest is invalid: " + checkpointID}
	}
	if m.FormatVersion != checkpoint.FormatVersion || m.CheckpointID != checkpointID {
		return checkpoint.Manifest{}, &InvalidError{Detail: "checkpoint manifest version or id mismatch: " + checkpointID}
	}
	return m, nil
}

func verifyBlobOnDisk(ctx context.Context, storeDir, sha string, expectedSize int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(sha) != 64 {
		return &InvalidError{Detail: "checkpoint manifest names invalid blob sha256: " + sha}
	}
	actual, size, err := sha256FileInSession(ctx, filepath.Join(storeDir, "blobs", sha))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &InvalidError{Detail: "retained checkpoint blob is missing: " + sha}
		}
		return fmt.Errorf("read checkpoint blob %s: %w", sha, err)
	}
	if actual != sha || (expectedSize >= 0 && size != expectedSize) {
		return &InvalidError{Detail: "checkpoint blob digest or size mismatch: " + sha}
	}
	return nil
}

func collectRootGitRefOIDs(headRef string, refs map[string]string) ([]string, error) {
	seen := make(map[string]bool)
	var oids []string
	addOID := func(oid string) {
		if !seen[oid] {
			seen[oid] = true
			oids = append(oids, oid)
		}
	}
	if head := strings.ToLower(strings.TrimSpace(headRef)); head != "" && !strings.HasPrefix(head, "refs/") {
		if !isGitOID(head) {
			return nil, fmt.Errorf("invalid git head_ref %q", headRef)
		}
		addOID(head)
	}
	refNames := make([]string, 0, len(refs))
	for ref := range refs {
		refNames = append(refNames, ref)
	}
	sort.Strings(refNames)
	for _, ref := range refNames {
		rawOID := refs[ref]
		oid := strings.ToLower(strings.TrimSpace(rawOID))
		if !isGitOID(oid) {
			return nil, fmt.Errorf("invalid git ref %q target %q", ref, rawOID)
		}
		addOID(oid)
	}
	return oids, nil
}

func collectRequiredGitOIDs(pg checkpoint.PrivateGitSnapshot) ([]string, []string, error) {
	seenOIDs := make(map[string]bool)
	seenPacks := make(map[string]bool)
	var requiredOIDs []string
	var requiredPacks []string

	addOID := func(oid string) {
		if !seenOIDs[oid] {
			seenOIDs[oid] = true
			requiredOIDs = append(requiredOIDs, oid)
		}
	}
	primaryOIDs, err := collectRootGitRefOIDs(pg.HeadRef, pg.Refs)
	if err != nil {
		return nil, nil, err
	}
	for _, oid := range primaryOIDs {
		addOID(oid)
	}
	for _, raw := range pg.RetainedObjects {
		trimmed := strings.TrimSpace(raw)
		if strings.HasPrefix(trimmed, "pack:") {
			packBase := strings.TrimSpace(strings.TrimPrefix(trimmed, "pack:"))
			packBase = strings.TrimSuffix(strings.TrimSuffix(packBase, ".pack"), ".idx")
			if !isValidGitPackBase(packBase) {
				return nil, nil, fmt.Errorf("invalid retained git pack %q", raw)
			}
			if !seenPacks[packBase] {
				seenPacks[packBase] = true
				requiredPacks = append(requiredPacks, packBase)
			}
			continue
		}
		oid := strings.ToLower(trimmed)
		if !isGitOID(oid) {
			return nil, nil, fmt.Errorf("invalid retained git object id %q", raw)
		}
		addOID(oid)
	}
	rootIDs := make([]string, 0, len(pg.Roots))
	for rootID := range pg.Roots {
		if !isSafeCheckpointIdentity(rootID) {
			return nil, nil, fmt.Errorf("invalid git root id %q", rootID)
		}
		rootIDs = append(rootIDs, rootID)
	}
	sort.Strings(rootIDs)
	for _, rootID := range rootIDs {
		rootSnap := pg.Roots[rootID]
		rootOIDs, err := collectRootGitRefOIDs(rootSnap.HeadRef, rootSnap.Refs)
		if err != nil {
			return nil, nil, fmt.Errorf("root %q: %w", rootID, err)
		}
		for _, oid := range rootOIDs {
			addOID(oid)
		}
	}
	for _, objCID := range pg.ObjectCheckpoints {
		if !isSafeCheckpointIdentity(objCID) {
			return nil, nil, fmt.Errorf("invalid git object checkpoint id %q", objCID)
		}
	}
	return requiredOIDs, requiredPacks, nil
}

func isSafeCheckpointIdentity(s string) bool {
	s = strings.TrimSpace(s)
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, `/\`)
}

func isGitOID(oid string) bool {
	if len(oid) != 40 && len(oid) != 64 {
		return false
	}
	_, err := hex.DecodeString(oid)
	return err == nil
}

func isHexOnly(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

func isValidGitPackBase(base string) bool {
	if !strings.HasPrefix(base, "pack-") || strings.ContainsAny(base, `/\.`) {
		return false
	}
	return isHexOnly(strings.TrimPrefix(base, "pack-"))
}

func branchProjKey(branchRel string) string {
	parts := strings.Split(filepath.ToSlash(branchRel), "/")
	if len(parts) >= 2 && parts[0] == enginepaths.WorkerBranchesDirName && isLowerHex16(parts[1]) {
		return parts[1]
	}
	return ""
}

func walkGitObjectsDirIntoFiles(dir, prefix string, files map[string]archiveSource) error {
	return filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if path == dir && os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if entry.IsDir() {
			return nil
		}
		rel, rErr := filepath.Rel(dir, path)
		if rErr != nil {
			return rErr
		}
		info, iErr := entry.Info()
		if iErr != nil {
			return iErr
		}
		kind := fileKindRegular
		if info.Mode()&os.ModeSymlink != 0 {
			kind = fileKindSymlink
		}
		files[prefix+"/"+filepath.ToSlash(rel)] = archiveSource{path: path, kind: kind, mode: info.Mode().Perm()}
		return nil
	})
}

func verifyCheckpointGitClosureOnDisk(ctx context.Context, configDir, branchRel, storeDir, checkpointID string, pg checkpoint.PrivateGitSnapshot) error {
	ctx, closeClosureSession := ensureGitClosureSession(ctx)
	defer closeClosureSession()
	const syntheticStorePrefix = "worker-recovery/checkpoints"
	sharedFiles, err := loadSharedDiskGitObjectFiles(ctx, configDir, storeDir, branchProjKey(branchRel), syntheticStorePrefix)
	if err != nil {
		return err
	}
	cpFiles := make(map[string]archiveSource)
	walkCP := func(cid string) error {
		if !isSafeCheckpointIdentity(cid) {
			return &InvalidError{Detail: fmt.Sprintf("invalid git object checkpoint id %q", cid)}
		}
		cpDir := filepath.Join(storeDir, "checkpoints", cid, "git-objects")
		cpPrefix := syntheticStorePrefix + "/checkpoints/" + cid + "/git-objects"
		if err := walkGitObjectsDirIntoFiles(cpDir, cpPrefix, cpFiles); err != nil {
			return err
		}
		rootsDir := filepath.Join(storeDir, "checkpoints", cid, "git-objects-roots")
		entries, err := os.ReadDir(rootsDir)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		for _, entry := range entries {
			if !entry.IsDir() || !isSafeCheckpointIdentity(entry.Name()) {
				return &InvalidError{Detail: fmt.Sprintf("invalid git-objects-roots entry %q in checkpoint %s", entry.Name(), cid)}
			}
			rDir := filepath.Join(rootsDir, entry.Name())
			rPrefix := syntheticStorePrefix + "/checkpoints/" + cid + "/git-objects-roots/" + entry.Name()
			if err := walkGitObjectsDirIntoFiles(rDir, rPrefix, cpFiles); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walkCP(checkpointID); err != nil {
		return err
	}
	for _, objCID := range pg.ObjectCheckpoints {
		if err := walkCP(objCID); err != nil {
			return err
		}
	}
	files := sharedFiles
	if len(cpFiles) > 0 {
		files = make(map[string]archiveSource, len(sharedFiles)+len(cpFiles))
		for k, v := range sharedFiles {
			files[k] = v
		}
		for k, v := range cpFiles {
			files[k] = v
		}
	}
	return verifyCheckpointGitClosureInFiles(ctx, branchRel, syntheticStorePrefix, checkpointID, pg, files)
}
