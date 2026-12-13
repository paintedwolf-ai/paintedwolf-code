package watch

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/git"
)

const (
	MaxReconcileRoots = 8
	MaxReconcileFiles = 4096
	MaxReconcileBytes = 64 << 20
)

type manifestStore struct {
	mu      sync.Mutex
	entries map[string]map[string]string
}

func newManifestStore() *manifestStore {
	return &manifestStore{entries: make(map[string]map[string]string)}
}

func (m *manifestStore) key(watchID string, altIdx int) string {
	return fmt.Sprintf("%s:%d", watchID, altIdx)
}

func (m *manifestStore) set(watchID string, altIdx int, snap map[string]string) {
	if m == nil {
		return
	}
	cp := make(map[string]string, len(snap))
	for k, v := range snap {
		cp[k] = v
	}
	m.mu.Lock()
	m.entries[m.key(watchID, altIdx)] = cp
	m.mu.Unlock()
}

func (m *manifestStore) get(watchID string, altIdx int) (map[string]string, bool) {
	if m == nil {
		return nil, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	src, ok := m.entries[m.key(watchID, altIdx)]
	if !ok {
		return nil, false
	}
	cp := make(map[string]string, len(src))
	for k, v := range src {
		cp[k] = v
	}
	return cp, true
}

func (m *manifestStore) removeWatch(watchID string) {
	if m == nil || watchID == "" {
		return
	}
	prefix := watchID + ":"
	m.mu.Lock()
	for k := range m.entries {
		if strings.HasPrefix(k, prefix) {
			delete(m.entries, k)
		}
	}
	m.mu.Unlock()
}

func fileLedgerOrdCursorKey(index int) string {
	return fmt.Sprintf("file:ledger_ord:%d", index)
}

func fileManifestCursorKey(altIdx int) string {
	return fmt.Sprintf("file:manifest:%d", altIdx)
}

func initFileAndGitBaselines(ctx context.Context, s *Store, req *RegisterRequest) (map[int]map[string]string, *MatchInput, bool, error) {
	hasFile := false
	for _, c := range req.Conditions {
		if c.Kind == "file_change" {
			hasFile = true
		}
	}
	if hasFile {
		maxOrd, err := currentProjectLedgerOrdinal(s, ctx, req.Owner.ProjectID)
		if err != nil {
			return nil, nil, false, err
		}
		for i, c := range req.Conditions {
			if c.Kind == "file_change" {
				req.Cursors[fileLedgerOrdCursorKey(i)] = strconv.FormatInt(maxOrd, 10)
			}
		}
	}

	manifests := map[int]map[string]string{}
	rootCount := 0
	for altIdx, cond := range req.Conditions {
		switch cond.Kind {
		case "git_ref":
			seedObservation(req.Cursors, altIdx)
			grant, ok := boundWatchRoot(req.Authority, cond.Root)
			if !ok || grant.Path == "" {
				return nil, nil, false, invalidField(fmt.Sprintf("conditions.%d.root", altIdx), "watch root is unavailable")
			}
			oid, exists, err := git.ResolveFullRef(grant.Path, cond.Ref)
			if err != nil {
				return nil, nil, false, &ValidationError{Code: "WATCH_CONDITION_INVALID", Field: fmt.Sprintf("conditions.%d.root", altIdx), Message: err.Error()}
			}
			req.Cursors[gitRefCursorKey(altIdx)] = formatGitRefState(oid, exists)
		case "file_change":
			seedObservation(req.Cursors, altIdx)
			rootCount++
			if rootCount > MaxReconcileRoots {
				gap := &MatchInput{
					SourceKind:   "file_change",
					OccurrenceID: fmt.Sprintf("file_gap:roots:%d", altIdx),
					Outcome:      "coverage_exceeded",
					Evidence:     map[string]any{"kind": "file_change", "root": cond.Root, "path": cond.Path, "gap": "root_budget_exceeded"},
				}
				return manifests, gap, true, nil
			}
			grant, ok := boundWatchRoot(req.Authority, cond.Root)
			if !ok || grant.Path == "" {
				return nil, nil, false, invalidField(fmt.Sprintf("conditions.%d.root", altIdx), "watch root is unavailable")
			}
			snap, exceeded, gapReason, err := scanBoundedManifest(grant.Path, cond.Path, cond.Glob)
			if err != nil {
				return nil, nil, false, &ValidationError{Code: "WATCH_CONDITION_INVALID", Field: fmt.Sprintf("conditions.%d.path", altIdx), Message: err.Error()}
			}
			if exceeded {
				gap := &MatchInput{
					SourceKind:   "file_change",
					OccurrenceID: fmt.Sprintf("file_gap:budget:%d", altIdx),
					Outcome:      "coverage_exceeded",
					Evidence: map[string]any{
						"kind": "file_change",
						"root": cond.Root,
						"path": cond.Path,
						"gap":  gapReason,
					},
				}
				return manifests, gap, true, nil
			}
			manifests[altIdx] = snap
			req.Cursors[fileManifestCursorKey(altIdx)] = encodePersistedManifest(snap)
		}
	}
	return manifests, nil, false, nil
}

func encodePersistedManifest(snap map[string]string) string {
	if len(snap) <= 64 {
		raw, err := json.Marshal(snap)
		if err == nil && len(raw) <= 8192 {
			return string(raw)
		}
	}
	keys := make([]string, 0, len(snap))
	for k := range snap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		_, _ = io.WriteString(h, k+"\x00"+snap[k]+"\n")
	}
	return "digest:" + hex.EncodeToString(h.Sum(nil))
}

func decodePersistedManifest(raw string) (snap map[string]string, digestOnly string) {
	raw = strings.TrimSpace(raw)
	if d, ok := strings.CutPrefix(raw, "digest:"); ok {
		return nil, d
	}
	if strings.HasPrefix(raw, "{") {
		var m map[string]string
		if json.Unmarshal([]byte(raw), &m) == nil {
			return m, ""
		}
	}
	return nil, ""
}

type ledgerEffectRow struct {
	BranchID, FromRootID string
	EffectID             string
	Ordinal              int64
	RootID               string
	Path                 string
	FromPath             string
	Op                   string
	AfterSHA             string
	Cause                string
	ActorClass           string
	IsOwn                bool
}

func reconcileFileChangeAlternative(s *Store, ctx context.Context, reg Registration, altIdx int, cond awaitstore.Condition) (bool, error) {
	grant, ok := boundWatchRoot(reg.Authority, cond.Root)
	if !ok || grant.Path == "" {
		return true, markSourceWatchUnavailable(s, ctx, reg)
	}
	if _, statErr := os.Stat(grant.Path); statErr != nil {
		return true, markSourceWatchUnavailable(s, ctx, reg)
	}

	persisted := reg.Cursors[fileManifestCursorKey(altIdx)]
	prevSnap, digest := decodePersistedManifest(persisted)
	if digest != "" {
		if snap, ok := s.manifests.get(reg.WatchID, altIdx); ok && encodePersistedManifest(snap) == persisted {
			prevSnap = snap
		}
	}
	through, err := currentProjectLedgerOrdinal(s, ctx, reg.Owner.ProjectID)
	if err != nil {
		return false, err
	}
	curSnap, exceeded, gapReason, err := scanBoundedManifest(grant.Path, cond.Path, cond.Glob)
	if err != nil {
		return true, markSourceWatchUnavailable(s, ctx, reg)
	}
	if ok, err := authorizeSourceRead(ctx, s, reg); !ok || err != nil {
		return true, err
	}
	if exceeded {
		return sourceCoverageGap(ctx, s, reg, altIdx, cond, gapReason)
	}
	last, err := strconv.ParseInt(reg.Cursors[fileLedgerOrdCursorKey(altIdx)], 10, 64)
	if err != nil {
		return false, err
	}
	effects, err := queryNewLedgerEffects(s, ctx, reg.WatchID, reg.Owner, grant, cond, last, through)
	if errors.Is(err, errLedgerCoverage) {
		return sourceCoverageGap(ctx, s, reg, altIdx, cond, "ledger_budget_exceeded")
	}
	if err != nil {
		return false, err
	}
	sample := beginSample(reg, altIdx)
	matched := false
	for _, effect := range effects {
		var input *MatchInput
		if !effect.IsOwn || cond.IncludeOwn {
			evidence := map[string]any{"kind": "file_change", "root": cond.Root, "path": effect.Path, "op": effect.Op, "effect_id": effect.EffectID, "actor_class": effect.ActorClass}
			if effect.FromPath != "" {
				evidence["from_path"] = effect.FromPath
			}
			input = &MatchInput{SourceKind: "file_change", OccurrenceID: "file_effect:" + effect.EffectID, Outcome: "satisfied", Evidence: evidence}
		}
		updates := map[string]string{fileLedgerOrdCursorKey(altIdx): strconv.FormatInt(effect.Ordinal, 10)}
		if prevSnap != nil {
			applyLedgerEffect(prevSnap, effect)
			updates[fileManifestCursorKey(altIdx)] = encodePersistedManifest(prevSnap)
		}
		changed, err := sample.commit(ctx, s, input, updates)
		if err != nil {
			return matched, err
		}
		if !changed && input != nil {
			// A rename can already have been presented by its other selector.
			changed, err = sample.advance(ctx, s, updates)
			if changed {
				maps.Copy(sample.reg.Cursors, updates)
			}
			input = nil
		}
		if err != nil || !changed {
			return matched, err
		}
		if input != nil {
			matched = true
			if !reg.Lifecycle.Repeat {
				return true, nil
			}
		}
	}
	return sample.recordDiskChanges(ctx, s, cond, prevSnap, curSnap, through, matched, len(effects) > 0)
}

func sourceCoverageGap(ctx context.Context, s *Store, reg Registration, index int, cond awaitstore.Condition, reason string) (bool, error) {
	if reg.Owner.Kind != OwnerPerson {
		sample := beginSample(reg, index)
		changed, err := sample.commit(ctx, s, &MatchInput{SourceKind: "file_change", Outcome: "coverage_exceeded", Evidence: map[string]any{
			"kind": "file_change", "root": cond.Root, "path": cond.Path, "gap": reason,
		}}, map[string]string{})
		if err != nil || !changed {
			return false, err
		}
	}
	return true, markSourceWatchUnavailable(s, ctx, reg)
}

func (sample *sourceSample) recordDiskChanges(ctx context.Context, s *Store, cond awaitstore.Condition, previous, current map[string]string, through int64, matched, hasLedger bool) (bool, error) {
	manifest, ledger := fileManifestCursorKey(sample.index), fileLedgerOrdCursorKey(sample.index)
	encoded := encodePersistedManifest(current)
	ordinal := strconv.FormatInt(through, 10)
	updates := map[string]string{manifest: encoded, ledger: ordinal}
	if previous == nil && !hasLedger && encoded != sample.reg.Cursors[manifest] {
		return sample.commit(ctx, s, &MatchInput{SourceKind: "file_change", Outcome: "resync", Evidence: map[string]any{
			"kind": "file_change", "root": cond.Root, "path": cond.Path, "resync": true, "actor_class": "unattributed",
		}}, updates)
	}
	if previous != nil {
		for _, d := range diffManifests(previous, current) {
			ev := map[string]any{"kind": "file_change", "root": cond.Root, "path": d.path, "op": d.op, "actor_class": "unattributed"}
			if d.fromPath != "" {
				ev["from_path"] = d.fromPath
				delete(previous, d.fromPath)
			}
			if d.op == "delete" {
				delete(previous, d.path)
			} else {
				previous[d.path] = d.afterDigest
			}
			updates[manifest] = encodePersistedManifest(previous)
			ok, err := sample.commit(ctx, s, &MatchInput{SourceKind: "file_change", Outcome: "satisfied", Evidence: ev}, updates)
			if err != nil || !ok {
				return matched, err
			}
			matched = true
			if !sample.reg.Lifecycle.Repeat {
				return true, nil
			}
		}
	}
	if sample.reg.Cursors[ledger] != ordinal || sample.reg.Cursors[manifest] != encoded {
		updates[manifest] = encoded
		if ok, err := sample.commit(ctx, s, nil, updates); err != nil || !ok {
			return matched, err
		}
	}
	s.manifests.set(sample.reg.WatchID, sample.index, current)
	return matched, nil
}

type manifestDiff struct {
	op           string
	path         string
	fromPath     string
	beforeDigest string
	afterDigest  string
}

func diffManifests(prev, cur map[string]string) []manifestDiff {
	var created, deleted, modified []string
	for p, curHash := range cur {
		prevHash, existed := prev[p]
		if !existed {
			created = append(created, p)
		} else if prevHash != curHash {
			modified = append(modified, p)
		}
	}
	for p := range prev {
		if _, exists := cur[p]; !exists {
			deleted = append(deleted, p)
		}
	}
	sort.Strings(created)
	sort.Strings(deleted)
	sort.Strings(modified)

	usedDeleted := map[string]bool{}
	var out []manifestDiff
	for _, cPath := range created {
		cHash := cur[cPath]
		matchedFrom := ""
		for _, dPath := range deleted {
			if !usedDeleted[dPath] && prev[dPath] == cHash && strings.HasPrefix(cHash, "sha256:") {
				matchedFrom = dPath
				usedDeleted[dPath] = true
				break
			}
		}
		if matchedFrom != "" {
			out = append(out, manifestDiff{op: "rename", path: cPath, fromPath: matchedFrom, beforeDigest: prev[matchedFrom], afterDigest: cHash})
		} else {
			out = append(out, manifestDiff{op: "create", path: cPath, afterDigest: cHash})
		}
	}
	for _, mPath := range modified {
		out = append(out, manifestDiff{op: "write", path: mPath, beforeDigest: prev[mPath], afterDigest: cur[mPath]})
	}
	for _, dPath := range deleted {
		if !usedDeleted[dPath] {
			out = append(out, manifestDiff{op: "delete", path: dPath, beforeDigest: prev[dPath], afterDigest: "absent"})
		}
	}
	return out
}

func currentProjectLedgerOrdinal(s *Store, ctx context.Context, projectID string) (int64, error) {
	if strings.TrimSpace(projectID) == "" {
		return 0, nil
	}
	var maxOrd sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT MAX(ordinal) FROM source_effects WHERE project_id = ?`, strings.TrimSpace(projectID)).Scan(&maxOrd)
	if err != nil {
		return 0, err
	}
	return maxOrd.Int64, nil
}

func scanBoundedManifest(rootPath, selectorPath, globPattern string) (map[string]string, bool, string, error) {
	cleanRoot, err := filepath.Abs(rootPath)
	if err != nil {
		return nil, false, "", err
	}
	cleanRoot = filepath.Clean(cleanRoot)
	realRoot, err := filepath.EvalSymlinks(cleanRoot)
	if err != nil {
		return nil, false, "", err
	}
	realRoot = filepath.Clean(realRoot)

	selClean := path.Clean(strings.TrimSpace(selectorPath))
	targetAbs := cleanRoot
	if selClean != "." && selClean != "" {
		targetAbs = filepath.Join(cleanRoot, filepath.FromSlash(selClean))
	}
	if !isWithinDir(cleanRoot, targetAbs) {
		return nil, false, "", fmt.Errorf("selector escapes root")
	}

	if targetAbs != cleanRoot {
		parent, err := filepath.EvalSymlinks(filepath.Dir(targetAbs))
		if err != nil && !os.IsNotExist(err) {
			return nil, false, "", err
		}
		if err == nil && !isWithinDir(realRoot, parent) {
			return nil, false, "", fmt.Errorf("selector parent escapes root")
		}
	}
	manifest := make(map[string]string)
	info, err := os.Lstat(targetAbs)
	if os.IsNotExist(err) {
		return manifest, false, "", nil
	}
	if err != nil {
		return nil, false, "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		dest, lErr := os.Readlink(targetAbs)
		if lErr != nil {
			return nil, false, "", lErr
		}
		resolvedTarget := dest
		if !filepath.IsAbs(resolvedTarget) {
			resolvedTarget = filepath.Join(filepath.Dir(targetAbs), resolvedTarget)
		}
		if evalDest, eErr := filepath.EvalSymlinks(resolvedTarget); eErr == nil && !isWithinDir(realRoot, evalDest) {
			return nil, false, "", fmt.Errorf("symlink selector points outside authorized root")
		}
		if !isWithinDir(cleanRoot, filepath.Clean(resolvedTarget)) && !isWithinDir(realRoot, filepath.Clean(resolvedTarget)) {
			return nil, false, "", fmt.Errorf("symlink selector points outside authorized root")
		}
		rel := relToRoot(cleanRoot, targetAbs)
		if selectorMatchesRelPath(rel, selClean, globPattern) {
			manifest[rel] = "link:" + dest
		}
		return manifest, false, "", nil
	}

	if !info.IsDir() {
		rel := relToRoot(cleanRoot, targetAbs)
		if !selectorMatchesRelPath(rel, selClean, globPattern) {
			return manifest, false, "", nil
		}
		if info.Size() > MaxReconcileBytes {
			return nil, true, "byte_budget_exceeded", nil
		}
		digest, hErr := hashRegularFile(targetAbs)
		if hErr == nil && digest != "" {
			manifest[rel] = digest
		}
		return manifest, false, "", nil
	}

	var totalBytes int64
	queue := []string{targetAbs}
	for len(queue) > 0 {
		dir := queue[0]
		queue = queue[1:]
		entries, rErr := os.ReadDir(dir)
		if rErr != nil {
			continue
		}
		for _, entry := range entries {
			name := entry.Name()
			if name == ".git" {
				continue
			}
			full := filepath.Join(dir, name)
			rel := relToRoot(cleanRoot, full)
			linfo, lErr := os.Lstat(full)
			if lErr != nil {
				continue
			}
			if linfo.Mode()&os.ModeSymlink != 0 {
				dest, dErr := os.Readlink(full)
				if dErr != nil {
					continue
				}
				cand := dest
				if !filepath.IsAbs(cand) {
					cand = filepath.Join(dir, cand)
				}
				// Never traverse symlinks escaping the root; record in-root link targets safely.
				if !isWithinDir(cleanRoot, filepath.Clean(cand)) && !isWithinDir(realRoot, filepath.Clean(cand)) {
					continue
				}
				if selectorMatchesRelPath(rel, selClean, globPattern) {
					if len(manifest)+1 > MaxReconcileFiles {
						return nil, true, "file_budget_exceeded", nil
					}
					manifest[rel] = "link:" + dest
				}
				continue
			}
			if linfo.IsDir() {
				queue = append(queue, full)
				continue
			}
			if !linfo.Mode().IsRegular() || !selectorMatchesRelPath(rel, selClean, globPattern) {
				continue
			}
			if len(manifest)+1 > MaxReconcileFiles {
				return nil, true, "file_budget_exceeded", nil
			}
			if totalBytes+linfo.Size() > MaxReconcileBytes {
				return nil, true, "byte_budget_exceeded", nil
			}
			digest, hErr := hashRegularFile(full)
			if hErr != nil || digest == "" {
				continue
			}
			totalBytes += linfo.Size()
			manifest[rel] = digest
		}
	}
	return manifest, false, "", nil
}

func hashRegularFile(fullPath string) (string, error) {
	f, err := os.Open(fullPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return "", err
	}
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(f, MaxReconcileBytes+1)); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

func isWithinDir(root, candidate string) bool {
	root = filepath.Clean(root)
	candidate = filepath.Clean(candidate)
	return candidate == root || strings.HasPrefix(candidate, root+string(os.PathSeparator))
}

func relToRoot(cleanRoot, fullPath string) string {
	rel, err := filepath.Rel(cleanRoot, fullPath)
	if err != nil {
		return filepath.ToSlash(fullPath)
	}
	return filepath.ToSlash(rel)
}

func selectorMatchesRelPath(relPath, selectorPath, globPattern string) bool {
	relPath = path.Clean(strings.TrimPrefix(filepath.ToSlash(relPath), "./"))
	sel := path.Clean(strings.TrimPrefix(filepath.ToSlash(selectorPath), "./"))
	if sel != "." && sel != "" {
		if relPath != sel && !strings.HasPrefix(relPath, sel+"/") {
			return false
		}
	}
	globPattern = strings.TrimSpace(globPattern)
	if globPattern == "" {
		return true
	}
	return matchWatchGlob(globPattern, relPath) || (sel != "." && sel != "" && strings.HasPrefix(relPath, sel+"/") && matchWatchGlob(globPattern, strings.TrimPrefix(relPath, sel+"/")))
}

func matchWatchGlob(pattern, candidate string) bool {
	pSegs := splitSlashSegments(path.Clean(pattern))
	cSegs := splitSlashSegments(path.Clean(candidate))
	return matchSegments(pSegs, cSegs)
}

func splitSlashSegments(s string) []string {
	if s == "" || s == "." {
		return nil
	}
	return strings.Split(s, "/")
}

func matchSegments(pSegs, cSegs []string) bool {
	if len(pSegs) == 0 {
		return len(cSegs) == 0
	}
	if pSegs[0] == "**" {
		if matchSegments(pSegs[1:], cSegs) {
			return true
		}
		return len(cSegs) > 0 && matchSegments(pSegs, cSegs[1:])
	}
	if len(cSegs) == 0 {
		return false
	}
	ok, err := path.Match(pSegs[0], cSegs[0])
	if err != nil || !ok {
		return false
	}
	return matchSegments(pSegs[1:], cSegs[1:])
}
