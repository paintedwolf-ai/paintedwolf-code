package checkpoint

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
)

// GitRefImportRecord durably records checkpoint ref import intent and expected prior OIDs before ref mutation.
type GitRefImportRecord struct {
	CheckpointID string            `json:"checkpoint_id,omitempty"`
	WorkerID     string            `json:"worker_id"`
	PlannedRefs  map[string]string `json:"planned_refs"`
	ExpectedOld  map[string]string `json:"expected_old,omitempty"`
	Completed    bool              `json:"completed"`
}

// ResolveGitDirs resolves the worktree gitDir and shared commonGitDir for repoRoot,
// rejecting symlinks and requiring external gitdir/commondir paths to reside under authorizedDirs.
func ResolveGitDirs(repoRoot string, authorizedDirs ...string) (gitDir, commonGitDir string, err error) {
	if repoRoot = filepath.Clean(repoRoot); repoRoot == "" || repoRoot == "." {
		return "", "", fmt.Errorf("checkpoint: repository root is required")
	}
	if err := validateResolvedGitDir(repoRoot); err != nil {
		return "", "", fmt.Errorf("%w: %w", ErrUnauthorizedGitDir, err)
	}
	dotGit := filepath.Join(repoRoot, ".git")
	st, err := os.Lstat(dotGit)
	if err != nil {
		return "", "", fmt.Errorf("%w: resolve .git at %s: %w", ErrUnauthorizedGitDir, dotGit, err)
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return "", "", fmt.Errorf("%w: .git is a symbolic link at %s", ErrUnauthorizedGitDir, dotGit)
	}
	if st.IsDir() {
		gitDir = dotGit
	} else if st.Mode().IsRegular() {
		raw, rErr := readBoundedFile(dotGit, 4096)
		if rErr != nil {
			return "", "", rErr
		}
		gitDir, err = privategit.ParseGitdirPointer(repoRoot, string(raw))
		if err != nil {
			return "", "", fmt.Errorf("%w: invalid .git file at %s: %w", ErrUnauthorizedGitDir, dotGit, err)
		}
		if err := validateResolvedGitDir(gitDir); err != nil {
			return "", "", err
		}
	} else {
		return "", "", fmt.Errorf("checkpoint: unsupported .git entry at %s", dotGit)
	}
	if commonGitDir, err = resolveCommonGitDir(gitDir); err != nil {
		return "", "", err
	}
	if gitDir == dotGit && commonGitDir == gitDir {
		return gitDir, commonGitDir, nil
	}
	allowed := append([]string{repoRoot}, authorizedDirs...)
	if !isPathWithinAuthorized(gitDir, allowed) || (commonGitDir != gitDir && !isPathWithinAuthorized(commonGitDir, allowed)) {
		return "", "", fmt.Errorf("%w: gitdir=%s commondir=%s", ErrUnauthorizedGitDir, gitDir, commonGitDir)
	}
	return gitDir, commonGitDir, nil
}

func resolveCommonGitDir(gitDir string) (string, error) {
	commonGitDir, commonFile := gitDir, filepath.Join(gitDir, "commondir")
	if cst, err := os.Lstat(commonFile); err == nil {
		if cst.Mode()&os.ModeSymlink != 0 || !cst.Mode().IsRegular() {
			return "", fmt.Errorf("%w: invalid commondir entry at %s", ErrUnauthorizedGitDir, commonFile)
		}
		rawCommon, rErr := readBoundedFile(commonFile, 4096)
		if rErr != nil {
			return "", rErr
		}
		commonGitDir, err = privategit.ResolveMarker(gitDir, rawCommon)
		if err != nil {
			return "", fmt.Errorf("%w: invalid commondir content at %s: %w", ErrUnauthorizedGitDir, commonFile, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if commonGitDir == gitDir {
		return commonGitDir, nil
	}
	return commonGitDir, validateResolvedGitDir(commonGitDir)
}

func validateResolvedGitDir(dir string) error {
	st, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("checkpoint: git directory %s unavailable: %w", dir, err)
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		return fmt.Errorf("%w: invalid git directory %s", ErrUnauthorizedGitDir, dir)
	}
	return nil
}

func isPathWithinAuthorized(target string, allowed []string) bool {
	absTarget, err := filepath.Abs(target)
	realTarget, rErr := filepath.EvalSymlinks(absTarget)
	if err != nil || rErr != nil {
		return false
	}
	for _, root := range allowed {
		absRoot, aErr := filepath.Abs(root)
		realRoot, eErr := filepath.EvalSymlinks(absRoot)
		if strings.TrimSpace(root) != "" && aErr == nil && eErr == nil && (realTarget == realRoot || strings.HasPrefix(realTarget, realRoot+string(filepath.Separator))) {
			return true
		}
	}
	return false
}

// ValidateGitRefSegment validates a single path component of a Git ref name.
func ValidateGitRefSegment(seg, label string) error {
	if seg == "" || seg == "." || seg == ".." || strings.HasPrefix(seg, ".") || strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, ".lock") {
		return fmt.Errorf("checkpoint: invalid %s segment %q", label, seg)
	}
	if strings.Contains(seg, "..") || strings.Contains(seg, "@{") {
		return fmt.Errorf("checkpoint: forbidden sequence in %s segment %q", label, seg)
	}
	for _, r := range seg {
		if r <= 0x20 || r == 0x7f || strings.ContainsRune(`~^:?*[\`, r) {
			return fmt.Errorf("checkpoint: illegal character in %s segment %q", label, seg)
		}
	}
	return nil
}

// ValidateGitRefName strictly validates a Git reference name and returns its normalized suffix under refs/.
func ValidateGitRefName(ref string) (string, error) {
	if ref == "" || strings.TrimSpace(ref) != ref || strings.Contains(ref, `\`) || strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/") || strings.Contains(ref, "//") {
		return "", fmt.Errorf("checkpoint: invalid git ref name %q", ref)
	}
	trimmed := strings.TrimPrefix(ref, "refs/")
	if trimmed == "" {
		return "", fmt.Errorf("checkpoint: empty git ref name %q", ref)
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if err := ValidateGitRefSegment(seg, "ref"); err != nil {
			return "", err
		}
	}
	return trimmed, nil
}

// A first import can create an absent ref. Once landed, the recorded tip
// must still be there, unless this very update is already visible.
func validRefTransition(before, after, prior string) bool {
	return before == after || before == prior
}

type plannedRefWrite struct{ dstRef, oid, expectedPriorOID string }

// ImportAndValidateCheckpointGitRefs publishes each root's new Git objects from the checkpoint store
// into that root's repository over its established history, records durable import intent, and
// updates refs in one update-ref transaction. Imported refs are keyed "<repository key>:<ref>", but those
// of the primary root's own repository by name alone. A repository that the project does not have has
// nothing to import them into; its objects stay retained with the checkpoint.
func ImportAndValidateCheckpointGitRefs(
	ctx context.Context, sources GitObjectSources, checkpointID, workerID string, git PrivateGitSnapshot,
	targetRoots map[string]string, primaryRoot string, authorizedGitDirs ...string,
) (map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !git.HasRefs() {
		return nil, nil
	}
	cleanWorker, cleanCheckpoint := strings.TrimSpace(workerID), strings.TrimSpace(checkpointID)
	if err := ValidateGitRefSegment(cleanWorker, "worker"); err != nil {
		return nil, err
	}
	if cleanCheckpoint != "" {
		if err := ValidateGitRefSegment(cleanCheckpoint, "checkpoint"); err != nil {
			return nil, err
		}
	}
	request := rootRefImport{
		storeDir: sources.StoreDir, retained: sources.Retained, checkpointID: cleanCheckpoint, workerID: cleanWorker,
		objectCheckpoints: git.ObjectCheckpoints, authorizedGitDirs: authorizedGitDirs, resolveGitDirs: sources.resolveGitDirs,
	}
	targets, err := git.refTargets(ctx, targetRoots, primaryRoot)
	if err != nil {
		return nil, err
	}
	imported := map[string]string{}
	for _, target := range targets {
		request.gitRefTarget = target
		planned, err := importRootRefs(ctx, request)
		if err != nil {
			return nil, err
		}
		prefix := ""
		if target.objectsKey != "" {
			prefix = target.objectsKey + ":"
		}
		for ref, oid := range planned {
			imported[prefix+ref] = oid
		}
	}
	return imported, nil
}

type gitRefTarget struct {
	repoRoot              string
	rootDir, rootPath     string // The root around the repository, and the repository's folder in it.
	targetKey             string
	objectsKey            string // Empty for the primary repository's checkpoint objects.
	refs, priorLandedRefs map[string]string
}

// Resolve every repository before importing any refs. Journal preparation and
// import must agree about which have a target. Each comes before the one around it, so that no commit
// arrives before the inner commits it names.
func (g PrivateGitSnapshot) refTargets(ctx context.Context, roots map[string]string, primary string) ([]gitRefTarget, error) {
	var targets []gitRefTarget
	add := func(key, objectsKey string, named, prior map[string]string) error {
		if len(named) == 0 {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rootID, rel := key, "."
		if objectsKey != "" {
			var err error
			if rootID, rel, err = SplitRepositoryKey(key); err != nil {
				return err
			}
		}
		rootDir := roots[rootID]
		if rootDir == "" {
			return fmt.Errorf("checkpoint: git refs name unknown root %q", rootID)
		}
		dir, hasRepo, err := repositoryFolder(rootDir, rel)
		if err != nil {
			return err
		}
		if hasRepo {
			targets = append(targets, gitRefTarget{
				repoRoot: dir, rootDir: rootDir, rootPath: rel, targetKey: key, objectsKey: objectsKey, refs: named, priorLandedRefs: prior,
			})
		}
		return nil
	}
	keys := innerFirst(g.Roots)
	inner := slices.IndexFunc(keys, func(key string) bool { return !strings.Contains(key, "/") })
	if inner < 0 {
		inner = len(keys)
	}
	addAll := func(keys []string) error {
		for _, key := range keys {
			root := g.Roots[key]
			if root.Made {
				continue
			}
			if len(root.Refs) != 0 && key == primary {
				return fmt.Errorf("checkpoint: invalid secondary git root %q", key)
			}
			if err := add(key, key, root.Refs, root.PriorLandedRefs); err != nil {
				return err
			}
		}
		return nil
	}
	if err := addAll(keys[:inner]); err != nil {
		return nil, err
	}
	if err := add(primary, "", g.Refs, g.PriorLandedRefs); err != nil {
		return nil, err
	}
	if err := addAll(keys[inner:]); err != nil {
		return nil, err
	}
	return targets, nil
}

// MadeRepositories lists, by RepositoryKey, the repositories that the worker made.
func (g PrivateGitSnapshot) MadeRepositories() []string {
	return slices.DeleteFunc(innerFirst(g.Roots), func(key string) bool { return !g.Roots[key].Made })
}

// WithoutProject lists, by RepositoryKey, the repositories with commits for which the project has no
// repository. A landing cannot import those.
func (g PrivateGitSnapshot) WithoutProject(roots map[string]string) ([]string, error) {
	var keys []string
	for _, key := range innerFirst(g.Roots) {
		root := g.Roots[key]
		if len(root.Refs) == 0 {
			continue
		}
		rootID, rel, err := SplitRepositoryKey(key)
		if err != nil {
			return nil, err
		}
		if root.Made {
			keys = append(keys, key)
			continue
		}
		if roots[rootID] == "" {
			return nil, fmt.Errorf("checkpoint: git refs name unknown root %q", rootID)
		}
		if _, found, err := repositoryFolder(roots[rootID], rel); err != nil {
			return nil, err
		} else if !found {
			keys = append(keys, key)
		}
	}
	return keys, nil
}

// checkGitRepoDir distinguishes a missing or inaccessible target folder (error)
// from an existing directory that has no Git repository (false, nil).
func checkGitRepoDir(dir string) (bool, error) {
	st, err := os.Stat(dir)
	if err != nil {
		return false, err
	}
	if !st.IsDir() {
		return false, fmt.Errorf("%w: %q is not a directory", layeredfs.ErrInvalidRoot, dir)
	}
	_, err = os.Lstat(filepath.Join(dir, ".git"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func ensureMinimalGitDirLayout(gitDir, commonGitDir string) error {
	existing := make(map[string]bool, 8)
	if entries, err := os.ReadDir(commonGitDir); err == nil {
		for _, d := range entries {
			existing[d.Name()] = true
		}
	}
	for _, name := range []string{"objects", "refs"} {
		if !existing[name] {
			if err := os.MkdirAll(filepath.Join(commonGitDir, name), 0o750); err != nil {
				return err
			}
		}
	}
	ensureFile := func(dir, name, content string) error {
		if _, err := os.Lstat(filepath.Join(dir, name)); errors.Is(err, os.ErrNotExist) {
			return writeAtomicJSONOrText(dir, name, []byte(content), 0o644)
		}
		return nil
	}
	if !existing["config"] {
		if err := ensureFile(commonGitDir, "config", "[core]\n\trepositoryformatversion = 0\n"); err != nil {
			return err
		}
	}
	if !existing["HEAD"] {
		if err := ensureFile(commonGitDir, "HEAD", "ref: refs/heads/main\n"); err != nil {
			return err
		}
	}
	if filepath.Clean(gitDir) != filepath.Clean(commonGitDir) {
		return ensureFile(gitDir, "HEAD", "ref: refs/heads/main\n")
	}
	return nil
}

// GitObjectSources are where a checkpoint's objects may come from: the objects it and its stacked
// parents exported into the store, and the engine's retained stores holding the history they build
// on. Only objects the worker's tips reach over the destination's boundary are taken from either.
type GitObjectSources struct {
	StoreDir       string
	Retained       []string
	resolveGitDirs func(target gitRefTarget) (string, string, error)
}

type rootRefImport struct {
	gitRefTarget
	storeDir, checkpointID, workerID string
	retained                         []string
	objectCheckpoints                []string
	authorizedGitDirs                []string
	resolveGitDirs                   func(target gitRefTarget) (string, string, error)
}

func (req rootRefImport) plan(ctx context.Context) ([]string, []plannedRefWrite, error) {
	refNames := make([]string, 0, len(req.refs))
	for name := range req.refs {
		refNames = append(refNames, name)
	}
	sort.Strings(refNames)
	var (
		tipOIDs []string
		writes  []plannedRefWrite
	)
	for _, refName := range refNames {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		cleanRel, nameErr := ValidateGitRefName(refName)
		if nameErr != nil {
			return nil, nil, nameErr
		}
		oid := strings.ToLower(strings.TrimSpace(req.refs[refName]))
		if !isHexOID(oid) || isAllZeroOID(oid) {
			return nil, nil, fmt.Errorf("checkpoint: invalid git oid %q for ref %q", oid, refName)
		}
		tipOIDs = append(tipOIDs, oid)
		priorOID := strings.ToLower(strings.TrimSpace(req.priorLandedRefs[refName]))
		writes = append(writes, plannedRefWrite{dstRef: "refs/lycaon/workers/" + req.workerID + "/" + cleanRel, oid: oid, expectedPriorOID: priorOID})
		if req.checkpointID != "" {
			writes = append(writes, plannedRefWrite{dstRef: "refs/lycaon/checkpoints/" + req.checkpointID + "/" + cleanRel, oid: oid})
		}
	}
	return tipOIDs, writes, nil
}

func importRootRefs(ctx context.Context, req rootRefImport) (map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	resolve := req.resolveGitDirs
	if resolve == nil {
		resolve = func(target gitRefTarget) (string, string, error) {
			return ResolveGitDirs(target.repoRoot, append([]string{target.rootDir}, req.authorizedGitDirs...)...)
		}
	}
	gitDir, commonGitDir, err := resolve(req.gitRefTarget)
	if err != nil {
		return nil, err
	}
	if err := ensureMinimalGitDirLayout(gitDir, commonGitDir); err != nil {
		return nil, err
	}
	tipOIDs, writes, err := req.plan(ctx)
	if err != nil {
		return nil, err
	}
	pub := gitPublication{repoRoot: req.repoRoot, commonGitDir: commonGitDir, tips: tipOIDs}
	for _, id := range append([]string{req.checkpointID}, req.objectCheckpoints...) {
		if id != "" && strings.TrimSpace(req.storeDir) != "" {
			pub.sourceObjectDirs = append(pub.sourceObjectDirs, CheckpointGitObjectsDir(req.storeDir, id, req.objectsKey))
		}
	}
	pub.sourceObjectDirs = append(pub.sourceObjectDirs, req.retained...)
	tx, err := planCheckpointRefTransaction(req.storeDir, gitDir, commonGitDir, req.checkpointID, req.workerID, req.objectsKey, writes)
	if err != nil {
		return nil, err
	}
	if _, err := publishGitObjects(ctx, pub); err != nil {
		return nil, err
	}
	return tx.apply(ctx, req.repoRoot, commonGitDir, req.storeDir)
}

// refTransaction is a checked set of ref writes: each target is absent or already at its object.
type refTransaction struct {
	intentName string
	record     GitRefImportRecord
	commands   string
}

// planCheckpointRefTransaction refuses a write that conflicts with a ref or with a recorded intent before
// any object moves.
func planCheckpointRefTransaction(storeDir, gitDir, commonGitDir, cleanCheckpoint, cleanWorker, rootID string, writes []plannedRefWrite) (refTransaction, error) {
	planned := make(map[string]string, len(writes))
	for _, w := range writes {
		planned[w.dstRef] = w.oid
	}
	intentName := gitImportRecordName(cleanWorker, cleanCheckpoint, rootID)
	if strings.TrimSpace(storeDir) != "" {
		if raw, err := os.ReadFile(filepath.Join(storeDir, "promotions", intentName)); err == nil {
			var existing GitRefImportRecord
			if uErr := json.Unmarshal(raw, &existing); uErr != nil {
				return refTransaction{}, uErr
			}
			if existing.WorkerID != cleanWorker || !maps.Equal(existing.PlannedRefs, planned) {
				return refTransaction{}, fmt.Errorf("%w: conflicting durable ref import intent", ErrCheckpointRefConflict)
			}
		}
	}
	packed := loadPackedRefsMap(commonGitDir, gitDir)
	expectedOld := make(map[string]string, len(writes))
	var commands strings.Builder
	for _, w := range writes {
		curOID := resolveExistingGitRefWithPacked(commonGitDir, gitDir, w.dstRef, packed)
		if !validRefTransition(curOID, w.oid, w.expectedPriorOID) {
			return refTransaction{}, fmt.Errorf("%w: %s has %s, want %s", ErrCheckpointRefConflict, w.dstRef, curOID, w.oid)
		}
		if curOID != "" && curOID != w.oid {
			expectedOld[w.dstRef] = curOID
			_, _ = fmt.Fprintf(&commands, "update %s %s %s\n", w.dstRef, w.oid, curOID)
			continue
		}
		expectedOld[w.dstRef] = curOID
		op := "create"
		if curOID == w.oid {
			op = "verify"
		}
		_, _ = fmt.Fprintf(&commands, "%s %s %s\n", op, w.dstRef, w.oid)
	}
	return refTransaction{
		intentName: intentName,
		record:     GitRefImportRecord{CheckpointID: cleanCheckpoint, WorkerID: cleanWorker, PlannedRefs: planned, ExpectedOld: expectedOld},
		commands:   commands.String(),
	}, nil
}

// apply records the intent, then writes every ref in one update-ref transaction, which refuses a ref
// that moved since the plan.
func (tx refTransaction) apply(ctx context.Context, primaryDir, commonGitDir, storeDir string) (map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rec := tx.record
	if err := saveGitRefImportRecord(storeDir, tx.intentName, rec); err != nil {
		return nil, err
	}
	out, code, err := gitexec.Run(ctx, primaryDir, []string{"--git-dir=" + commonGitDir, "update-ref", "--stdin"}, gitexec.Opts{Profile: gitexec.ProfileHermetic, Input: []byte(tx.commands)})
	if err != nil || code != 0 {
		return nil, errors.Join(err, fmt.Errorf("%w: update-ref failed (exit %d): %s", ErrCheckpointRefConflict, code, strings.TrimSpace(string(out))))
	}
	rec.Completed = true
	return rec.PlannedRefs, saveGitRefImportRecord(storeDir, tx.intentName, rec)
}

func gitImportRecordName(workerID, checkpointID, key string) string {
	if key == "" {
		return "git-import-" + workerID + "--" + checkpointID + ".json"
	}
	return "git-import-" + workerID + "--" + checkpointID + "--" + RepositoryDirName(key) + ".json"
}

func saveGitRefImportRecord(storeDir, intentName string, rec GitRefImportRecord) error {
	if strings.TrimSpace(storeDir) == "" {
		return nil
	}
	raw, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicJSONOrText(filepath.Join(storeDir, "promotions"), intentName, raw, 0o600)
}

func loadPackedRefsMap(commonGitDir, gitDir string) map[string]string {
	dirs := []string{commonGitDir}
	if filepath.Clean(gitDir) != filepath.Clean(commonGitDir) {
		dirs = []string{gitDir, commonGitDir}
	}
	out := make(map[string]string)
	for _, baseDir := range dirs {
		if raw, err := readBoundedFile(filepath.Join(baseDir, "packed-refs"), 8<<20); err == nil {
			for _, line := range strings.Split(string(raw), "\n") {
				f := strings.Fields(strings.TrimSpace(line))
				if len(f) >= 2 && !strings.HasPrefix(f[0], "#") && !strings.HasPrefix(f[0], "^") && isHexOID(strings.ToLower(f[0])) {
					out[f[1]] = strings.ToLower(f[0])
				}
			}
		}
	}
	return out
}

func resolveExistingGitRefWithPacked(commonGitDir, gitDir, dstRef string, packed map[string]string) string {
	dirs := []string{commonGitDir}
	if filepath.Clean(gitDir) != filepath.Clean(commonGitDir) {
		dirs = []string{commonGitDir, gitDir}
	}
	for _, baseDir := range dirs {
		if raw, err := readBoundedFile(filepath.Join(baseDir, filepath.FromSlash(dstRef)), 256); err == nil {
			if oid := strings.ToLower(strings.TrimSpace(string(raw))); isHexOID(oid) {
				return oid
			}
		}
	}
	return packed[dstRef]
}

// CheckpointGitObjectsDir is where a checkpoint keeps the objects its refs add for one repository; an
// empty key is the primary root's own.
func CheckpointGitObjectsDir(storeDir, checkpointID, key string) string {
	if key == "" {
		return filepath.Join(storeDir, "checkpoints", checkpointID, "git-objects")
	}
	return filepath.Join(storeDir, "checkpoints", checkpointID, "git-objects-roots", RepositoryDirName(key))
}

func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("checkpoint: read %s failed or exceeded limit: %w", path, err)
	}
	return data, nil
}

func isHexOID(s string) bool {
	_, err := hex.DecodeString(s)
	return err == nil && (len(s) == 40 || len(s) == 64)
}
func isAllZeroOID(s string) bool { return strings.Trim(s, "0") == "" }
