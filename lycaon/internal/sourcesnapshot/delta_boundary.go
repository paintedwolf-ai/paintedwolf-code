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

// resolveDeltaPaths reconciles incoming delta paths with carried and newly
// crossed budget boundaries. A non-empty SurveyReason requires a full root
// resurvey to preserve parity with direct capture.
func (s *Store) resolveDeltaPaths(ctx context.Context, c *rootCandidate, paths []string) ([]string, SurveyReason, error) {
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
	needsRootResurvey := budgets.SubtreeEntries > 0 || budgets.WalkEntries > 0

	var (
		rootHandle  *os.Root
		checkedDirs map[string]dirProbeOutcome
	)
	defer func() {
		if rootHandle != nil {
			_ = rootHandle.Close()
		}
	}()

	remapped := false
	out := make([]string, 0, len(collapsed))
	for _, rel := range collapsed {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		if rel == "." {
			return nil, SurveyOverflow, nil
		}
		mapped, reason, changed, err := s.reconcileDeltaPath(ctx, c, rel, nestedBudgeted, budgets.DirectoryEntries, needsRootResurvey, &rootHandle, &checkedDirs)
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

func (s *Store) reconcileDeltaPath(
	ctx context.Context,
	c *rootCandidate,
	rel string,
	nestedBudgeted []Boundary,
	dirCap int,
	needsRootResurvey bool,
	rootHandle **os.Root,
	checkedDirs *map[string]dirProbeOutcome,
) (mapped string, reason SurveyReason, changed bool, err error) {
	mapped = rel
	for _, b := range nestedBudgeted {
		if rel != b.Path && !underDir(rel, b.Path) && !underDir(b.Path, rel) {
			continue
		}
		if needsRootResurvey || b.Reason == string(sandbox.BoundarySubtreeCap) {
			return "", SurveyBudgetBoundary, false, nil
		}
		if underDir(rel, b.Path) {
			mapped = b.Path
			changed = true
		}
	}
	if dirCap <= 0 {
		return mapped, "", changed, nil
	}
	if *rootHandle == nil {
		handle, openErr := os.OpenRoot(c.root.Path)
		if openErr != nil {
			if ctx.Err() != nil {
				return "", "", false, ctx.Err()
			}
			return "", SurveyBudgetBoundary, false, nil
		}
		*rootHandle = handle
		*checkedDirs = make(map[string]dirProbeOutcome)
	}
	existingRegular, err := s.isExistingAdmittedRegularFile(ctx, c, *rootHandle, mapped)
	if err != nil || existingRegular {
		return mapped, "", changed, err
	}
	nextMapped, probeReason, probeChanged, err := s.probeAncestors(ctx, c, *rootHandle, mapped, dirCap, needsRootResurvey, *checkedDirs)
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
func (s *Store) isExistingAdmittedRegularFile(ctx context.Context, c *rootCandidate, rootHandle *os.Root, rel string) (bool, error) {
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
		info, err := rootHandle.Lstat(filepath.FromSlash(dir))
		if err != nil || !info.IsDir() {
			return false, nil
		}
	}
	info, err := rootHandle.Lstat(filepath.FromSlash(rel))
	if err != nil || !info.Mode().IsRegular() {
		return false, nil
	}
	if entry, ok := c.overrides[rel]; ok {
		return entry != nil, nil
	}
	_, found, err := s.manifestLookup(ctx, c.base, c.root.Path, rel)
	if err != nil {
		return false, err
	}
	return found, nil
}

// probeAncestors walks rel's ancestors top-down from "." to path.Dir(rel),
// respecting scope pruning and opening directories confined and nonblocking.
func (s *Store) probeAncestors(
	ctx context.Context,
	c *rootCandidate,
	rootHandle *os.Root,
	rel string,
	limit int,
	needsRootResurvey bool,
	checked map[string]dirProbeOutcome,
) (mapped string, reason SurveyReason, changed bool, err error) {
	for _, dir := range ancestorDirs(rel) {
		if err := ctx.Err(); err != nil {
			return "", "", false, err
		}
		outcome, seen := checked[dir]
		if !seen {
			if dir != "." {
				if _, prune := c.scope.PruneDir(dir, absPath(c.root.Path, dir)); prune {
					outcome = dirProbePruned
					checked[dir] = outcome
				}
			}
			if !seen && outcome != dirProbePruned {
				outcome, err = s.probeDirCap(ctx, rootHandle, dir, limit)
				if err != nil {
					return "", "", false, err
				}
				checked[dir] = outcome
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
			if dir == "." || needsRootResurvey {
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
// listing exceeds limit, without blocking on FIFOs or following symlinks.
func (s *Store) probeDirCap(ctx context.Context, rootHandle *os.Root, dir string, limit int) (dirProbeOutcome, error) {
	if err := ctx.Err(); err != nil {
		return dirProbeUnknown, err
	}
	var (
		sub *os.Root
		f   *os.File
		err error
	)
	if dir == "." {
		f, err = rootHandle.Open(".")
	} else {
		relOS := filepath.FromSlash(dir)
		info, lstatErr := rootHandle.Lstat(relOS)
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
		sub, err = rootHandle.OpenRoot(relOS)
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
	s.deltas.diag.dirProbes.Add(1)
	remaining := limit + 1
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
