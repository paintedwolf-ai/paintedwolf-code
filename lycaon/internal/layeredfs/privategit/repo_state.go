package privategit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/layeredfs"
)

const durableRepoFormatVersion = 1

type durableRepoStatus string

const (
	repoStatusNoSourceRepo durableRepoStatus = "no_source_repo"
	repoStatusEstablished  durableRepoStatus = "established"
	repoStatusFailed       durableRepoStatus = "failed"
)

type durableRepoRecord struct {
	FormatVersion  int               `json:"format_version"`
	RepoRel        string            `json:"repo_rel"`
	Status         durableRepoStatus `json:"status"`
	PrivateGitDir  string            `json:"private_git_dir,omitempty"`
	LeaseID        string            `json:"lease_id,omitempty"`
	InitialHeadOID string            `json:"initial_head_oid,omitempty"`
	InitialRefs    map[string]string `json:"initial_refs,omitzero"`
}

func durableRepoStatePath(mgr *Manager, viewID, repoRel string) string {
	if mgr == nil || strings.TrimSpace(mgr.cfg.BackingDir) == "" || strings.TrimSpace(viewID) == "" {
		return ""
	}
	return filepath.Join(mgr.cfg.BackingDir, "views", viewID, "repo-state", sanitizeRepoKey(repoRel)+".json")
}

func expectedPrivateGitLocations(mgr *Manager, view *managedView, viewID, repoRel string) []string {
	if mgr == nil || strings.TrimSpace(mgr.cfg.BackingDir) == "" || strings.TrimSpace(viewID) == "" {
		return nil
	}
	repoRel = cleanSlashRel(repoRel)
	backingGitDir := privateGitDirUnder(mgr.cfg.BackingDir, viewID, repoRel)
	locs := []string{filepath.Clean(backingGitDir)}
	if mgr.canonBackingDir != "" {
		locs = append(locs, privateGitDirUnder(mgr.canonBackingDir, viewID, repoRel))
	}
	if view != nil && !view.kernelMounted && view.worktreeDir != "" && filepath.Clean(view.worktreeDir) != filepath.Clean(view.trunkDir) {
		targetWT := view.worktreeDir
		if repoRel != "." {
			targetWT = filepath.Join(view.worktreeDir, filepath.FromSlash(repoRel))
		}
		locs = append(locs, filepath.Clean(filepath.Join(targetWT, ".git")))
		if view.canonWorktreeDir != "" {
			canonTargetWT := view.canonWorktreeDir
			if repoRel != "." {
				canonTargetWT = filepath.Join(view.canonWorktreeDir, filepath.FromSlash(repoRel))
			}
			locs = append(locs, filepath.Clean(filepath.Join(canonTargetWT, ".git")))
		}
	}
	return locs
}

func isAllowedPrivateGitLocation(mgr *Manager, view *managedView, viewID, repoRel, candidate string) bool {
	if strings.TrimSpace(candidate) == "" || !filepath.IsAbs(candidate) {
		return false
	}
	cleanCand := filepath.Clean(candidate)
	for _, allowed := range expectedPrivateGitLocations(mgr, view, viewID, repoRel) {
		if allowed != "" && cleanCand == filepath.Clean(allowed) {
			return true
		}
	}
	return false
}

func validateDurableRepoRecord(mgr *Manager, view *managedView, viewID, expectedRepoRel string, rec durableRepoRecord) error {
	expectedRepoRel = cleanSlashRel(expectedRepoRel)
	if rec.FormatVersion != durableRepoFormatVersion {
		return fmt.Errorf("%w: %w: unsupported format_version %d", layeredfs.ErrGitPending, ErrInvalidRepoStateRecord, rec.FormatVersion)
	}
	if rec.RepoRel == "" || cleanSlashRel(rec.RepoRel) != expectedRepoRel {
		return fmt.Errorf("%w: %w: repo_rel %q does not match expected %q", layeredfs.ErrGitPending, ErrInvalidRepoStateRecord, rec.RepoRel, expectedRepoRel)
	}
	switch rec.Status {
	case repoStatusEstablished:
		if !isAllowedPrivateGitLocation(mgr, view, viewID, expectedRepoRel, rec.PrivateGitDir) {
			return fmt.Errorf("%w: %w: invalid private_git_dir %q for %q", layeredfs.ErrGitPending, ErrInvalidRepoStateRecord, rec.PrivateGitDir, expectedRepoRel)
		}
		if rec.InitialHeadOID != "" && (len(rec.InitialHeadOID) != 40 || !isHexString(rec.InitialHeadOID)) {
			return fmt.Errorf("%w: %w: invalid initial_head_oid %q", layeredfs.ErrGitPending, ErrInvalidRepoStateRecord, rec.InitialHeadOID)
		}
		for ref, oid := range rec.InitialRefs {
			if !isValidGitRefName(ref) || len(oid) != 40 || !isHexString(oid) {
				return ErrInvalidRepoStateRecord
			}
		}
		if strings.TrimSpace(rec.LeaseID) == "" {
			return fmt.Errorf("%w: %w: established repository record missing lease_id", layeredfs.ErrGitPending, ErrInvalidRepoStateRecord)
		}
	case repoStatusNoSourceRepo:
		if rec.PrivateGitDir != "" || rec.LeaseID != "" || rec.InitialHeadOID != "" || rec.InitialRefs != nil {
			return fmt.Errorf("%w: %w: no_source_repo record cannot carry private git state", layeredfs.ErrGitPending, ErrInvalidRepoStateRecord)
		}
	case repoStatusFailed:
	default:
		return fmt.Errorf("%w: %w: unknown status %q", layeredfs.ErrGitPending, ErrInvalidRepoStateRecord, rec.Status)
	}
	return nil
}

func readDurableRepoRecord(mgr *Manager, view *managedView, viewID, repoRel string) (durableRepoRecord, bool, error) {
	p := durableRepoStatePath(mgr, viewID, repoRel)
	if p == "" {
		return durableRepoRecord{}, false, fmt.Errorf("%w: %w: empty repo state path", layeredfs.ErrGitPending, ErrInvalidRepoStateRecord)
	}
	info, err := os.Lstat(p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return durableRepoRecord{}, false, nil
		}
		return durableRepoRecord{}, false, fmt.Errorf("%w: %w: lstat %s: %w", layeredfs.ErrGitPending, ErrInvalidRepoStateRecord, p, err)
	}
	// A record names every ref the repository started with, so the repository alone decides its size.
	if !info.Mode().IsRegular() || info.Size() <= 0 {
		return durableRepoRecord{}, false, fmt.Errorf("%w: %w: invalid file mode or size for %s", layeredfs.ErrGitPending, ErrInvalidRepoStateRecord, p)
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return durableRepoRecord{}, false, fmt.Errorf("%w: %w: read %s: %w", layeredfs.ErrGitPending, ErrInvalidRepoStateRecord, p, err)
	}
	rec, err := decodeRepoRecord(p, raw)
	if err != nil {
		return durableRepoRecord{}, false, err
	}
	if err := validateDurableRepoRecord(mgr, view, viewID, repoRel, rec); err != nil {
		return durableRepoRecord{}, false, err
	}
	return rec, true, nil
}

func decodeRepoRecord(p string, raw []byte) (durableRepoRecord, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var rec durableRepoRecord
	if err := dec.Decode(&rec); err != nil {
		return durableRepoRecord{}, fmt.Errorf("%w: %w: decode %s: %w", layeredfs.ErrGitPending, ErrInvalidRepoStateRecord, p, err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return durableRepoRecord{}, fmt.Errorf("%w: %w: trailing data in %s", layeredfs.ErrGitPending, ErrInvalidRepoStateRecord, p)
	}
	return rec, nil
}

func writeDurableRepoRecord(mgr *Manager, view *managedView, viewID string, rec durableRepoRecord) error {
	rec.FormatVersion = durableRepoFormatVersion
	rec.RepoRel = cleanSlashRel(rec.RepoRel)
	if err := validateDurableRepoRecord(mgr, view, viewID, rec.RepoRel, rec); err != nil {
		return err
	}
	if mgr != nil && mgr.cfg.FailRepoStateWriteHook != nil {
		if err := mgr.cfg.FailRepoStateWriteHook(viewID, rec.RepoRel, string(rec.Status)); err != nil {
			return fmt.Errorf("%w: %w: %w", layeredfs.ErrGitPending, ErrInvalidRepoStateRecord, err)
		}
	}
	p := durableRepoStatePath(mgr, viewID, rec.RepoRel)
	if p == "" {
		return fmt.Errorf("%w: %w: empty repo state path", layeredfs.ErrGitPending, ErrInvalidRepoStateRecord)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return fmt.Errorf("%w: %w: mkdir %s: %w", layeredfs.ErrGitPending, ErrInvalidRepoStateRecord, filepath.Dir(p), err)
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("%w: %w: marshal: %w", layeredfs.ErrGitPending, ErrInvalidRepoStateRecord, err)
	}
	if _, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.PathLocation(p),
		Source:   bytes.NewReader(raw),
		Mode:     0o600,
		DirMode:  0o755,
	}); err != nil {
		return fmt.Errorf("%w: %w: write %s: %w", layeredfs.ErrGitPending, ErrInvalidRepoStateRecord, p, err)
	}
	return nil
}

func repoInitIntentPath(mgr *Manager, viewID, repoRel string) string {
	if mgr == nil || strings.TrimSpace(mgr.cfg.BackingDir) == "" || strings.TrimSpace(viewID) == "" {
		return ""
	}
	return filepath.Join(mgr.cfg.BackingDir, "views", viewID, "repo-intent", sanitizeRepoKey(repoRel)+".intent")
}

func writeRepoInitIntent(mgr *Manager, viewID, repoRel string) error {
	p := repoInitIntentPath(mgr, viewID, repoRel)
	if p == "" {
		return fmt.Errorf("empty repo init intent path")
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	_, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.PathLocation(p),
		Source:   bytes.NewReader([]byte("1\n")),
		Mode:     0o600,
		DirMode:  0o755,
	})
	return err
}

func removeRepoInitIntent(mgr *Manager, viewID, repoRel string) {
	if p := repoInitIntentPath(mgr, viewID, repoRel); p != "" {
		_ = os.Remove(p)
	}
}

func discoverPriorPrivateStateEvidence(mgr *Manager, view *managedView, viewID, repoRel string) (string, bool) {
	if mgr == nil || strings.TrimSpace(mgr.cfg.BackingDir) == "" || strings.TrimSpace(viewID) == "" {
		return "", false
	}
	repoRel = cleanSlashRel(repoRel)
	backingGitDir := privateGitDirUnder(mgr.cfg.BackingDir, viewID, repoRel)
	if info, err := os.Lstat(backingGitDir); err == nil && info.IsDir() {
		return backingGitDir, true
	}
	if view != nil && !view.kernelMounted && view.worktreeDir != "" && filepath.Clean(view.worktreeDir) != filepath.Clean(view.trunkDir) {
		targetWT := view.worktreeDir
		if repoRel != "." {
			targetWT = filepath.Join(view.worktreeDir, filepath.FromSlash(repoRel))
		}
		wtGitDir := filepath.Join(targetWT, ".git")
		if info, err := os.Lstat(wtGitDir); err == nil && info.IsDir() {
			return wtGitDir, true
		}
	}
	if intentPath := repoInitIntentPath(mgr, viewID, repoRel); intentPath != "" {
		if _, err := os.Lstat(intentPath); err == nil {
			return "", true
		}
	}
	stageBase := filepath.Join(mgr.cfg.BackingDir, "views", viewID, "git-staging")
	if entries, err := os.ReadDir(stageBase); err == nil && len(entries) > 0 {
		return "", true
	}
	return "", false
}

// hasObject reports whether the repository's own objects include oid.
func (r *openedRepo) hasObject(ctx context.Context, store *RetainedObjectStore, oid string) (bool, error) {
	objRoot, err := openFolderIn(r.root, "objects")
	if err != nil {
		return false, nil
	}
	defer func() { _ = objRoot.Close() }()
	if info, err := objRoot.Lstat(filepath.Join(oid[:2], oid[2:])); err == nil && info.Mode().IsRegular() {
		return true, nil
	}
	packs, err := openFolderIn(objRoot, "pack")
	if err != nil {
		return false, nil
	}
	defer func() { _ = packs.Close() }()
	entries, err := (&entryBudget{of: EntriesPackFiles, limit: maxPackEntries}).list(packs)
	if err != nil {
		return false, nil
	}
	for _, de := range entries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".idx") {
			continue
		}
		base := strings.TrimSuffix(de.Name(), ".idx")
		if _, err := objRoot.Lstat(filepath.Join("pack", base+".pack")); err != nil {
			continue
		}
		members, comp, err := parsePackIndexOIDsFromRoot(ctx, store.rootDir, objRoot, filepath.Join("pack", de.Name()))
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if err != nil {
			continue
		}
		if comp != nil && comp.containsHex(oid) {
			return true, nil
		}
		if _, ok := members[oid]; ok {
			return true, nil
		}
	}
	return false, nil
}

// requireObjects refuses an object that neither the store, the project nor the repository holds. A
// canceled search says nothing about the repository.
func (r *openedRepo) requireObjects(ctx context.Context, store *RetainedObjectStore, project []authorizedObjectDir, oids []string) error {
	missing := slices.DeleteFunc(slices.Clone(oids), func(oid string) bool {
		return len(oid) != 40 || !isHexString(oid) || storeHasObjectOnDisk(store, oid)
	})
	if dirs := presentObjectDirs(project); len(missing) > 0 && len(dirs) > 0 {
		present, err := presentObjects(ctx, store, dirs, missing)
		if err != nil {
			return fmt.Errorf("%w: look for objects in the project: %w", layeredfs.ErrGitPending, err)
		}
		missing = slices.DeleteFunc(missing, func(oid string) bool { return present[oid] })
	}
	for _, oid := range missing {
		held, err := r.hasObject(ctx, store, oid)
		if err != nil {
			return fmt.Errorf("%w: look for object %s: %w", layeredfs.ErrGitPending, oid, err)
		}
		if !held {
			return fmt.Errorf("%w: %w: object %s is missing", layeredfs.ErrGitPending, ErrCorruptObjectStore, oid)
		}
	}
	return nil
}

// presentObjects gives those of oids that the store or dirs have.
func presentObjects(ctx context.Context, store *RetainedObjectStore, dirs, oids []string) (map[string]bool, error) {
	check, err := newCheckRepo(store.ObjectsDir(), dirs...)
	if err != nil {
		return nil, err
	}
	defer check.close()
	return check.present(ctx, oids)
}

func verifyEstablishedPrivateRepo(
	ctx context.Context,
	mgr *Manager,
	view *managedView,
	viewID, repoRel string,
	repo *initializedRepo,
	durable durableRepoRecord,
	hasDurable bool,
	fallbackGitDir string,
) (privateGitDir, lease, initialHead string, project []authorizedObjectDir, err error) {
	repoRel = cleanSlashRel(repoRel)
	gitDir := ""
	leaseID := durable.LeaseID
	headOID := durable.InitialHeadOID
	if repo != nil {
		if repo.privateGitDir != "" {
			gitDir = repo.privateGitDir
		}
		if repo.leaseID != "" {
			leaseID = repo.leaseID
		}
		if repo.initialHeadOID != "" {
			headOID = repo.initialHeadOID
		}
	}
	if gitDir == "" {
		gitDir = durable.PrivateGitDir
	}
	if gitDir == "" {
		gitDir = fallbackGitDir
	}
	if !isAllowedPrivateGitLocation(mgr, view, viewID, repoRel, gitDir) {
		return "", "", "", nil, fmt.Errorf("%w: %w: invalid established private repository path %q", layeredfs.ErrGitPending, ErrInvalidRepoStateRecord, gitDir)
	}
	if _, err := os.Stat(filepath.Join(gitDir, "HEAD")); err != nil {
		return "", "", "", nil, fmt.Errorf("%w: established private repository HEAD unavailable: %w", layeredfs.ErrGitPending, err)
	}
	if mgr == nil || mgr.store == nil {
		return "", "", "", nil, fmt.Errorf("%w: %w: retained object store unavailable for established private repository", layeredfs.ErrGitPending, ErrCorruptObjectStore)
	}
	opened, err := openViewRepo(mgr, view, gitDir)
	if err != nil {
		return "", "", "", nil, fmt.Errorf("%w: %w: open established private repository: %w", layeredfs.ErrGitPending, ErrCorruptObjectStore, err)
	}
	defer opened.close()
	if project, err = view.borrowProject(mgr, repoRel, opened); err != nil {
		return "", "", "", nil, fmt.Errorf("%w: borrow the project's objects: %w", layeredfs.ErrGitPending, err)
	}
	holder := viewID + ":" + repoRel
	if hasDurable && repo != nil && repo.leaseID != "" && durable.LeaseID != "" && durable.LeaseID != repo.leaseID {
		return "", "", "", nil, fmt.Errorf("%w: %w: durable lease_id %q does not match active lease %q", layeredfs.ErrGitPending, ErrCorruptObjectStore, durable.LeaseID, repo.leaseID)
	}
	if !hasDurable && strings.TrimSpace(leaseID) == "" {
		tipOIDs, _, err := opened.tips(ctx, mgr.store.ObjectsDir())
		if err != nil || len(tipOIDs) == 0 {
			return "", "", "", nil, fmt.Errorf("%w: %w: recover private repository refs for %q: %w", layeredfs.ErrGitPending, ErrCorruptObjectStore, repoRel, err)
		}
		_, reachable, err := opened.retain(ctx, mgr.store, retainRequest{tips: tipOIDs, project: project})
		if err != nil {
			return "", "", "", nil, fmt.Errorf("%w: %w: recover private repository objects for %q: %w", layeredfs.ErrGitPending, ErrCorruptObjectStore, repoRel, err)
		}
		leaseID, err = mgr.store.RetainForView(holder, reachable)
		if err != nil {
			return "", "", "", nil, fmt.Errorf("%w: %w: reacquire private repository lease for %q: %w", layeredfs.ErrGitPending, ErrCorruptObjectStore, repoRel, err)
		}
	} else if repo == nil || repo.leaseID == "" {
		if err := reacquirePersistedStoreLease(mgr.store, holder, leaseID); err != nil {
			return "", "", "", nil, fmt.Errorf("%w: %w: %w", layeredfs.ErrGitPending, ErrCorruptObjectStore, err)
		}
	}
	if !storeLeaseBoundAndIntactOnDisk(mgr.store, holder, leaseID) {
		return "", "", "", nil, fmt.Errorf("%w: %w: retained object store lease %q unavailable for established private repository", layeredfs.ErrGitPending, ErrCorruptObjectStore, leaseID)
	}
	if headOID == "" {
		if head, hErr := opened.head(); hErr == nil {
			headOID = head.oid
		}
	}
	named, rErr := opened.namedObjects()
	var tipOIDs []string
	if rErr == nil {
		tipOIDs, rErr = named.beyond(durable.InitialRefs).tips(ctx, mgr.store.ObjectsDir())
	}
	if rErr != nil {
		return "", "", "", nil, fmt.Errorf("%w: %w: inspect established private repository refs/index: %w", layeredfs.ErrGitPending, ErrCorruptObjectStore, rErr)
	}
	if headOID != "" {
		tipOIDs = append(tipOIDs, headOID)
	}
	if err := opened.requireObjects(ctx, mgr.store, project, tipOIDs); err != nil {
		return "", "", "", nil, err
	}
	return gitDir, leaseID, headOID, project, nil
}
