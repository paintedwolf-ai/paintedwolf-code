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
	"github.com/lycaon/lycaon/internal/policycode"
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
			oid, exists, err := git.ResolveFullRef(ctx, grant.Path, cond.Ref)
			if err != nil {
				return nil, nil, false, &ValidationError{Code: policycode.WatchConditionInvalid, Field: fmt.Sprintf("conditions.%d.root", altIdx), Message: err.Error()}
			}
			req.Cursors[gitRefCursorKey(altIdx)] = formatGitRefState(oid, exists)
		case "file_change":
			seedObservation(req.Cursors, altIdx)
			rootCount++
			if rootCount > MaxReconcileRoots {
				gap := &MatchInput{
					SourceKind:   "file_change",
					OccurrenceID: fmt.Sprintf("file_gap:roots:%d", altIdx),
					Outcome:      awaitstore.OutcomeCoverageExceeded,
					Evidence:     map[string]any{"kind": "file_change", "root": cond.Root, "path": cond.Path, "gap": "root_budget_exceeded"},
				}
				return manifests, gap, true, nil
			}
			grant, ok := boundWatchRoot(req.Authority, cond.Root)
			if !ok || grant.Path == "" {
				return nil, nil, false, invalidField(fmt.Sprintf("conditions.%d.root", altIdx), "watch root is unavailable")
			}
			snap, exceeded, gapReason, err := scanBoundedManifest(ctx, grant.Path, cond.Path, cond.Glob)
			if err != nil {
				return nil, nil, false, &ValidationError{Code: policycode.WatchConditionInvalid, Field: fmt.Sprintf("conditions.%d.path", altIdx), Message: err.Error()}
			}
			if exceeded {
				gap := &MatchInput{
					SourceKind:   "file_change",
					OccurrenceID: fmt.Sprintf("file_gap:budget:%d", altIdx),
					Outcome:      awaitstore.OutcomeCoverageExceeded,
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
	FromRootID          string
	EffectID            string
	Ordinal             int64
	RootID              string
	Path                string
	FromPath            string
	Op                  string
	BeforeSHA, AfterSHA string
	Cause               string
	ActorClass          string
	IsOwn               bool
}

func reconcileFileChangeAlternative(s *Store, ctx context.Context, reg Registration, altIdx int, cond awaitstore.Condition) (bool, error) {
	grant, ok := boundWatchRoot(reg.Authority, cond.Root)
	if !ok || grant.Path == "" {
		return true, markSourceWatchUnavailable(s, ctx, reg)
	}
	if _, statErr := os.Stat(grant.Path); statErr != nil {
		return handleSourceReadError(s, ctx, reg, cond.Kind, grant.Path, statErr)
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
	curSnap, exceeded, gapReason, err := scanBoundedManifest(ctx, grant.Path, cond.Path, cond.Glob)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if err != nil {
		return handleSourceReadError(s, ctx, reg, cond.Kind, grant.Path, err)
	}
	if ok, err := authorizeSourceRead(ctx, s, reg, cond.Kind); !ok || err != nil {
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
	if prevSnap == nil && len(effects) > 0 {
		prevSnap = recoverManifest(curSnap, effects, persisted)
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
			input = &MatchInput{SourceKind: "file_change", OccurrenceID: "file_effect:" + effect.EffectID, Outcome: awaitstore.OutcomeSatisfied, Evidence: evidence}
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
	return sample.recordDiskChanges(ctx, s, cond, prevSnap, curSnap, through, matched)
}

func sourceCoverageGap(ctx context.Context, s *Store, reg Registration, index int, cond awaitstore.Condition, reason string) (bool, error) {
	if reg.Owner.Kind != OwnerPerson {
		sample := beginSample(reg, index)
		changed, err := sample.commit(ctx, s, &MatchInput{SourceKind: "file_change", Outcome: awaitstore.OutcomeCoverageExceeded, Evidence: map[string]any{
			"kind": "file_change", "root": cond.Root, "path": cond.Path, "gap": reason,
		}}, map[string]string{})
		if err != nil || !changed {
			return false, err
		}
	}
	return true, markSourceWatchUnavailable(s, ctx, reg)
}

func (sample *sourceSample) recordDiskChanges(ctx context.Context, s *Store, cond awaitstore.Condition, previous, current map[string]string, through int64, matched bool) (bool, error) {
	manifest, ledger := fileManifestCursorKey(sample.index), fileLedgerOrdCursorKey(sample.index)
	encoded := encodePersistedManifest(current)
	ordinal := strconv.FormatInt(through, 10)
	updates := map[string]string{manifest: encoded, ledger: ordinal}
	if previous == nil && encoded != sample.reg.Cursors[manifest] {
		return sample.commit(ctx, s, &MatchInput{SourceKind: "file_change", Outcome: awaitstore.OutcomeResync, Evidence: map[string]any{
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
			ok, err := sample.commit(ctx, s, &MatchInput{SourceKind: "file_change", Outcome: awaitstore.OutcomeSatisfied, Evidence: ev}, updates)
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

	deletedByHash := make(map[string][]string)
	for _, name := range deleted {
		if hash := prev[name]; strings.HasPrefix(hash, "sha256:") {
			deletedByHash[hash] = append(deletedByHash[hash], name)
		}
	}
	usedDeleted := map[string]bool{}
	var out []manifestDiff
	for _, cPath := range created {
		cHash := cur[cPath]
		matchedFrom := ""
		if names := deletedByHash[cHash]; len(names) > 0 {
			matchedFrom = names[0]
			usedDeleted[matchedFrom] = true
			deletedByHash[cHash] = names[1:]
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

// Each pattern component visits each candidate component at most once.
// A run of recursive wildcards cannot multiply the work at every directory.
func matchSegments(pattern, candidate []string) bool {
	reachable := make([]bool, len(candidate)+1)
	reachable[0] = true
	for _, part := range pattern {
		if part == "**" {
			for i := range candidate {
				reachable[i+1] = reachable[i+1] || reachable[i]
			}
			continue
		}
		for i := len(candidate) - 1; i >= 0; i-- {
			match := false
			if reachable[i] {
				match, _ = path.Match(part, candidate[i])
			}
			reachable[i+1] = match
		}
		reachable[0] = false
	}
	return reachable[len(candidate)]
}
