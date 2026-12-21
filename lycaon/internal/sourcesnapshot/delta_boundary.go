package sourcesnapshot

import (
	"context"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/sandbox"
)

type dirProbeOutcome uint8

const (
	dirProbeOK dirProbeOutcome = iota
	dirProbePruned
	dirProbeExceeded
	dirProbeReconcile
	dirProbeUnknown
)

// deltaBoundaryReconciler reconciles incoming delta paths against carried and
// newly crossed budget boundaries while holding one lazily opened confined root
// handle and memoized ancestor probe outcomes for a single delta batch.
type deltaBoundaryReconciler struct {
	store             *Store
	candidate         *rootCandidate
	nestedBudgeted    []Boundary
	dirCap            int
	needsRootResurvey bool
	rootHandle        *os.Root
	checkedDirs       map[string]dirProbeOutcome
}

func resolveDeltaPaths(ctx context.Context, s *Store, c *rootCandidate, paths []string) ([]string, SurveyReason, error) {
	collapsed := collapsePaths(paths)
	if len(collapsed) == 0 {
		return nil, "", nil
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	var nestedBudgeted []Boundary
	for _, b := range c.boundaries {
		if !b.Budgeted() {
			continue
		}
		if b.Path == "." || b.Reason == string(sandbox.BoundaryWalkBudget) {
			return nil, SurveyBudgetBoundary, nil
		}
		nestedBudgeted = append(nestedBudgeted, b)
	}
	budgets := c.scope.Budgets()
	if len(nestedBudgeted) == 0 && budgets.DirectoryEntries <= 0 {
		return collapsed, "", nil
	}

	r := &deltaBoundaryReconciler{
		store:             s,
		candidate:         c,
		nestedBudgeted:    nestedBudgeted,
		dirCap:            budgets.DirectoryEntries,
		needsRootResurvey: budgets.SubtreeEntries > 0 || budgets.WalkEntries > 0,
	}
	defer r.close()
	return r.resolve(ctx, collapsed)
}

func (r *deltaBoundaryReconciler) close() {
	if r.rootHandle != nil {
		_ = r.rootHandle.Close()
		r.rootHandle = nil
	}
}

func (r *deltaBoundaryReconciler) resolve(ctx context.Context, collapsed []string) ([]string, SurveyReason, error) {
	remapped := false
	out := make([]string, 0, len(collapsed))
	for _, rel := range collapsed {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		if rel == "." {
			return nil, SurveyOverflow, nil
		}
		mapped, reason, changed, err := r.reconcilePath(ctx, rel)
		if err != nil {
			return nil, "", err
		}
		if reason != "" {
			return nil, reason, nil
		}
		if changed {
			remapped = true
		}
		out = append(out, mapped)
	}
	if remapped {
		return collapsePaths(out), "", nil
	}
	return out, "", nil
}

func (r *deltaBoundaryReconciler) reconcilePath(ctx context.Context, rel string) (mapped string, reason SurveyReason, changed bool, err error) {
	mapped = rel
	for _, b := range r.nestedBudgeted {
		if rel != b.Path && !underDir(rel, b.Path) && !underDir(b.Path, rel) {
			continue
		}
		if r.needsRootResurvey || b.Reason == string(sandbox.BoundarySubtreeCap) {
			return "", SurveyBudgetBoundary, false, nil
		}
		if underDir(rel, b.Path) {
			mapped = b.Path
			changed = true
		}
	}
	if r.dirCap <= 0 {
		return mapped, "", changed, nil
	}
	if r.rootHandle == nil {
		handle, openErr := os.OpenRoot(r.candidate.root.Path)
		if openErr != nil {
			if ctx.Err() != nil {
				return "", "", false, ctx.Err()
			}
			return "", SurveyBudgetBoundary, false, nil
		}
		r.rootHandle = handle
		r.checkedDirs = make(map[string]dirProbeOutcome)
	}
	existingRegular, err := r.isExistingAdmittedRegularFile(ctx, mapped)
	if err != nil || existingRegular {
		return mapped, "", changed, err
	}
	nextMapped, probeReason, probeChanged, err := r.probeAncestors(ctx, mapped)
	if err != nil || probeReason != "" {
		return "", probeReason, false, err
	}
	if probeChanged {
		return nextMapped, "", true, nil
	}
	return mapped, "", changed, nil
}

// isExistingAdmittedRegularFile reports whether rel is already admitted in the
// candidate's base manifest and still resolves to a regular file through only
// real (non-symlink) directories inside rootHandle.
//
// os.Root enforces confinement within the root but follows in-root intermediate
// symlinks; checking each ancestor component with Lstat rejects in-root symlink
// aliases without listing any directory.
func (r *deltaBoundaryReconciler) isExistingAdmittedRegularFile(ctx context.Context, rel string) (bool, error) {
	c := r.candidate
	if !c.isDelta() {
		return false, nil
	}
	for _, dir := range ancestorDirs(rel) {
		if dir == "." {
			continue
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if !isConfinedRealDir(r.rootHandle, dir) {
			return false, nil
		}
	}
	if !isConfinedRegularFile(r.rootHandle, rel) {
		return false, nil
	}
	if entry, ok := c.overrides[rel]; ok {
		return entry != nil, nil
	}
	_, found, err := r.store.manifestLookup(ctx, c.base, c.root.Path, rel)
	if err != nil {
		return false, err
	}
	return found, nil
}

func isConfinedRealDir(rootHandle *os.Root, rel string) bool {
	info, err := rootHandle.Lstat(filepath.FromSlash(rel))
	return err == nil && info.IsDir()
}

func isConfinedRegularFile(rootHandle *os.Root, rel string) bool {
	info, err := rootHandle.Lstat(filepath.FromSlash(rel))
	return err == nil && info.Mode().IsRegular()
}

// probeAncestors walks rel's ancestors top-down from "." to path.Dir(rel),
// respecting scope pruning and opening directories confined and nonblocking.
func (r *deltaBoundaryReconciler) probeAncestors(ctx context.Context, rel string) (mapped string, reason SurveyReason, changed bool, err error) {
	c := r.candidate
	for _, dir := range ancestorDirs(rel) {
		if err := ctx.Err(); err != nil {
			return "", "", false, err
		}
		outcome, seen := r.checkedDirs[dir]
		if !seen {
			if dir != "." {
				if _, prune := c.scope.PruneDir(dir, absPath(c.root.Path, dir)); prune {
					outcome = dirProbePruned
					r.checkedDirs[dir] = outcome
				}
			}
			if outcome != dirProbePruned {
				outcome, err = r.probeDirCap(ctx, dir)
				if err != nil {
					return "", "", false, err
				}
				r.checkedDirs[dir] = outcome
			}
		}
		switch outcome {
		case dirProbeOK:
			continue
		case dirProbePruned:
			return rel, "", false, nil
		case dirProbeReconcile:
			if dir == "." {
				return "", SurveyBudgetBoundary, false, nil
			}
			return dir, "", true, nil
		case dirProbeExceeded:
			if dir == "." || r.needsRootResurvey {
				return "", SurveyBudgetBoundary, false, nil
			}
			return dir, "", true, nil
		default:
			// Unknown/unreadable directory: fail closed to a full survey.
			return "", SurveyBudgetBoundary, false, nil
		}
	}
	return rel, "", false, nil
}

// probeDirCap checks whether dir inside rootHandle is a real directory whose
// listing exceeds dirCap, without blocking on FIFOs or following symlinks.
func (r *deltaBoundaryReconciler) probeDirCap(ctx context.Context, dir string) (dirProbeOutcome, error) {
	if err := ctx.Err(); err != nil {
		return dirProbeUnknown, err
	}
	var (
		sub *os.Root
		f   *os.File
		err error
	)
	if dir == "." {
		f, err = r.rootHandle.Open(".")
	} else {
		relOS := filepath.FromSlash(dir)
		info, lstatErr := r.rootHandle.Lstat(relOS)
		if lstatErr != nil {
			if ctx.Err() != nil {
				return dirProbeUnknown, ctx.Err()
			}
			if isReconcilableDirErr(lstatErr) {
				return dirProbeReconcile, nil
			}
			return dirProbeUnknown, nil
		}
		if !info.IsDir() {
			return dirProbeReconcile, nil
		}
		// OpenRoot confines directory opening to rootHandle without blocking on
		// a concurrent FIFO replacement; top-down component Lstat above rejects
		// in-root symlinks before descending.
		sub, err = r.rootHandle.OpenRoot(relOS)
		if err == nil {
			defer func() { _ = sub.Close() }()
			f, err = sub.Open(".")
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return dirProbeUnknown, ctx.Err()
		}
		if isReconcilableDirErr(err) {
			return dirProbeReconcile, nil
		}
		return dirProbeUnknown, nil
	}
	defer func() { _ = f.Close() }()
	r.store.deltas.diag.dirProbes.Add(1)
	remaining := r.dirCap + 1
	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			return dirProbeUnknown, err
		}
		batch := min(remaining, 256)
		chunk, readErr := f.ReadDir(batch)
		remaining -= len(chunk)
		if remaining <= 0 {
			return dirProbeExceeded, nil
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return dirProbeOK, nil
			}
			return dirProbeUnknown, nil
		}
	}
	return dirProbeExceeded, nil
}

func isReconcilableDirErr(err error) bool {
	return os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP)
}

func ancestorDirs(rel string) []string {
	parent := path.Dir(rel)
	if parent == "." {
		return []string{"."}
	}
	parts := strings.Split(parent, "/")
	dirs := make([]string, 0, len(parts)+1)
	dirs = append(dirs, ".")
	cur := ""
	for _, part := range parts {
		if cur == "" {
			cur = part
		} else {
			cur += "/" + part
		}
		dirs = append(dirs, cur)
	}
	return dirs
}
