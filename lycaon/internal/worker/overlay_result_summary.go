package worker

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	// MaxOverlayResultBytes is the hard JSON byte ceiling for model-facing
	// preview_overlay and promote_overlay tool outputs (I1).
	MaxOverlayResultBytes = 16 << 10
	// MaxOverlayHandleList caps handle lists in priority 1 of overlay tool results.
	MaxOverlayHandleList = 24
	// MaxRejectPathList caps offending path lists in promote rejections (I11).
	MaxRejectPathList = 24
	// MaxRejectPathListBytes caps the byte length of offending path lists in promote rejections (I11).
	MaxRejectPathListBytes = 2048
)

// OverlayToolResult is the bounded model-facing projection of preview_overlay
// and promote_overlay results. The in-memory api.WorkerMergeResult and Den API
// response are unchanged.
type OverlayToolResult struct {
	ResultHandle              string                               `json:"result_handle"`
	Mode                      string                               `json:"mode"`
	Status                    api.WorkerMergeStatus                `json:"merge_status,omitempty"`
	StatusCounts              map[api.WorkerPromotePathOutcome]int `json:"status_counts,omitempty"`
	FileStatusCounts          map[api.WorkerPromotePathOutcome]int `json:"file_status_counts,omitempty"`
	DirStatusCounts           map[api.WorkerPromotePathOutcome]int `json:"dir_status_counts,omitempty"`
	PromoteOrder              api.WorkerPromoteOrderKind           `json:"promote_order,omitempty"`
	PromoteAfter              []string                             `json:"promote_after,omitempty"`
	PromoteAfterOmitted       int                                  `json:"promote_after_omitted,omitempty"`
	BlockedBy                 []string                             `json:"blocked_by,omitempty"`
	BlockedByOmitted          int                                  `json:"blocked_by_omitted,omitempty"`
	OverlapOverlayIDs         []string                             `json:"overlap_overlay_ids,omitempty"`
	OverlapOverlayIDsOmitted  int                                  `json:"overlap_overlay_ids_omitted,omitempty"`
	SourceEvidence            *api.WorkerSourceEvidence            `json:"source_evidence,omitempty"`
	SourceEvidenceRefsOmitted int                                  `json:"source_evidence_refs_omitted,omitempty"`
	SpillPath                 string                               `json:"spill_path,omitempty"`
	Error                     string                               `json:"error,omitempty"`

	Changed *workercompletion.ChangedPathSummary `json:"changed,omitempty"`

	NotClean        []api.WorkerPromotePathStatus `json:"not_clean,omitempty"`
	NotCleanOmitted int                           `json:"not_clean_omitted,omitempty"`

	ConflictDigest        []api.WorkerPromoteConflictDigest `json:"conflict_digest,omitempty"`
	ConflictDigestOmitted int                               `json:"conflict_digest_omitted,omitempty"`

	ReadyResolutions        []api.WorkerReadyResolution `json:"ready_resolutions,omitempty"`
	ReadyResolutionsOmitted int                         `json:"ready_resolutions_omitted,omitempty"`
}

// PromotePathManifestRow is one physical line in promote-spills/<id>.paths.
type PromotePathManifestRow struct {
	Outcome api.WorkerPromotePathOutcome
	Kind    workercompletion.ChangedEntryKind
	InScope bool
	Path    string
}

func isSettledOrCleanOutcome(status api.WorkerPromotePathOutcome) bool {
	return status == api.WorkerPromotePathOutcomeClean ||
		status == api.WorkerPromotePathOutcomeApplied ||
		status == api.WorkerPromotePathOutcome("dropped")
}

func nextPromoteSpillID(base string) string {
	base = strings.TrimSpace(base)
	if base == "" {
		base = "spill"
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return ""
	}
	return base + "-" + hex.EncodeToString(nonce[:])
}

// ProjectOverlayToolResult projects an overlay merge result into the bounded
// model-facing summary (<= MaxOverlayResultBytes) in priority order, writing
// unique per-call promote-spills/<id>.json and promote-spills/<id>.paths
// whenever anything is omitted or a spill was already attached.
func ProjectOverlayToolResult(out api.WorkerMergeResult) (OverlayToolResult, error) {
	spillKey := strings.TrimSpace(out.JobID)
	if spillKey == "" {
		spillKey = strings.TrimSpace(out.ResultHandle)
	}
	hostDataDir := strings.TrimSpace(out.SpillHostDir)
	spillID := strings.TrimSpace(out.SpillID)
	var spillRel, pathsRel string
	if hostDataDir != "" && (spillID != "" || spillKey != "") {
		if spillID == "" {
			spillID = nextPromoteSpillID(spillKey)
		}
		spillRel = tooloutput.PromoteSpillRelPath(spillID)
		pathsRel = tooloutput.PromoteSpillPathsRelPath(spillID)
	}

	pathStatuses := effectivePathStatuses(out)
	changedEntries := effectiveChangedEntries(out, pathStatuses)
	statusCounts, fileStatusCounts, dirStatusCounts := buildStatusCountsByKind(pathStatuses, changedEntries)
	changedSummary := workercompletion.SummarizeChangedEntriesUnder(changedEntries, out.SuggestedPaths, out.FilterFolder)
	notCleanCandidates := buildNotCleanCandidates(pathStatuses)
	digestCandidates := out.ConflictDigest
	readyCandidates := buildNonCleanReadyCandidates(out.ReadyResolutions)

	promoteAfter, promoteAfterOmitted := capHandleList(out.PromoteAfter, MaxOverlayHandleList)
	blockedBy, blockedByOmitted := capHandleList(out.BlockedBy, MaxOverlayHandleList)
	overlapIDs, overlapOmitted := capHandleList(out.OverlapOverlayIDs, MaxOverlayHandleList)

	proj := OverlayToolResult{
		ResultHandle:             out.ResultHandle,
		Mode:                     out.Mode,
		Status:                   out.Status,
		StatusCounts:             statusCounts,
		FileStatusCounts:         fileStatusCounts,
		DirStatusCounts:          dirStatusCounts,
		PromoteOrder:             out.PromoteOrder,
		PromoteAfter:             promoteAfter,
		PromoteAfterOmitted:      promoteAfterOmitted,
		BlockedBy:                blockedBy,
		BlockedByOmitted:         blockedByOmitted,
		OverlapOverlayIDs:        overlapIDs,
		OverlapOverlayIDsOmitted: overlapOmitted,
		SourceEvidence:           cloneSourceEvidence(out.SourceEvidence),
		SpillPath:                out.SpillPath,
		Error:                    out.Error,
		NotCleanOmitted:          len(notCleanCandidates),
		ConflictDigestOmitted:    len(digestCandidates),
		ReadyResolutionsOmitted:  len(readyCandidates),
	}

	applySpillRefs := func(cand OverlayToolResult) OverlayToolResult {
		need := strings.TrimSpace(out.SpillPath) != "" || hasOverlayOmission(cand)
		if !need {
			return cand
		}
		if cand.SpillPath == "" && spillRel != "" {
			cand.SpillPath = spillRel
		}
		if cand.Changed != nil && pathsRel != "" {
			fitted := cand.Changed.WithPathsRef(pathsRel)
			cand.Changed = &fitted
		}
		return cand
	}

	fitCandidate := func(cand OverlayToolResult) (OverlayToolResult, int, bool) {
		withSpill := applySpillRefs(cand)
		raw, err := json.Marshal(withSpill)
		if err != nil || len(raw) > MaxOverlayResultBytes {
			return OverlayToolResult{}, 0, false
		}
		return cand, len(raw), true
	}

	// Ensure Priority 1 fits even under pathological handle/evidence strings.
	proj = shrinkPriority1ToFit(proj, applySpillRefs)

	// Priority 2: changed summary.
	var curBytes int
	if !changedSummary.Empty() {
		cand := proj
		cand.Changed = changedSummary.Clone()
		if next, n, ok := fitCandidate(cand); ok {
			proj = next
			curBytes = n
		}
	}
	if curBytes == 0 {
		raw, _ := json.Marshal(applySpillRefs(proj))
		curBytes = len(raw)
	}

	// Priority 3: not_clean (conflicts first).
	for _, row := range notCleanCandidates {
		if curBytes+24 > MaxOverlayResultBytes {
			break
		}
		if curBytes+len(row.Path)+16 > MaxOverlayResultBytes {
			continue
		}
		cand := proj
		cand.NotClean = append(proj.NotClean[:len(proj.NotClean):len(proj.NotClean)], row)
		cand.NotCleanOmitted = len(notCleanCandidates) - len(cand.NotClean)
		if next, n, ok := fitCandidate(cand); ok {
			proj = next
			curBytes = n
		}
	}

	// Priority 4: conflict_digest.
	for _, row := range digestCandidates {
		if curBytes+24 > MaxOverlayResultBytes {
			break
		}
		if curBytes+len(row.Path)+16 > MaxOverlayResultBytes {
			continue
		}
		cand := proj
		cand.ConflictDigest = append(proj.ConflictDigest[:len(proj.ConflictDigest):len(proj.ConflictDigest)], row)
		cand.ConflictDigestOmitted = len(digestCandidates) - len(cand.ConflictDigest)
		if next, n, ok := fitCandidate(cand); ok {
			proj = next
			curBytes = n
		}
	}

	// Priority 5: ready_resolutions (whole entry or not at all; never truncate proposed_content).
	for _, row := range readyCandidates {
		if curBytes+24 > MaxOverlayResultBytes {
			break
		}
		if len(row.ProposedContent) > MaxOverlayResultBytes || curBytes+len(row.Path)+len(row.ProposedContent)+16 > MaxOverlayResultBytes {
			continue
		}
		cand := proj
		cand.ReadyResolutions = append(proj.ReadyResolutions[:len(proj.ReadyResolutions):len(proj.ReadyResolutions)], row)
		cand.ReadyResolutionsOmitted = len(readyCandidates) - len(cand.ReadyResolutions)
		if next, n, ok := fitCandidate(cand); ok {
			proj = next
			curBytes = n
		}
	}

	needSpill := strings.TrimSpace(out.SpillPath) != "" || hasOverlayOmission(proj)
	if !needSpill {
		return proj, nil
	}

	var wroteJSONHere bool
	var jsonErr, pathsErr error
	if hostDataDir == "" || spillID == "" {
		jsonErr = fmt.Errorf("spill storage unavailable (host data dir or overlay id missing)")
	} else {
		if strings.TrimSpace(proj.SpillPath) == "" {
			rel, err := WritePromoteSpillWithCap(hostDataDir, spillID, out, out.SpillMaxBytes)
			if err != nil {
				jsonErr = err
			} else if rel != "" {
				proj.SpillPath = rel
				wroteJSONHere = true
			}
		}

		manifestRows := buildPromotePathManifestRows(pathStatuses, changedEntries, out.SuggestedPaths)
		if len(manifestRows) > 0 && jsonErr == nil {
			rel, err := WritePromoteSpillPathsWithCap(hostDataDir, spillID, manifestRows, out.SpillMaxBytes)
			if err != nil {
				pathsErr = err
			} else if rel != "" && proj.Changed != nil {
				fitted := proj.Changed.WithPathsRef(rel)
				proj.Changed = &fitted
			}
		}
	}

	if jsonErr == nil && pathsErr == nil {
		return proj, nil
	}

	// Spill detail could not be persisted completely.
	cause := spillWriteFailureSummary(jsonErr, pathsErr)
	mutated := out.Mode == "merge" && (out.Status == api.WorkerMergeStatusMerged || len(out.Applied) > 0)
	if mutated {
		// Post-mutation full or partial promotion: never return an ambiguous error
		// that could trigger a wholesale retry, and never advertise unreadable refs.
		if jsonErr != nil {
			proj.SpillPath = ""
		}
		if (jsonErr != nil || pathsErr != nil) && proj.Changed != nil {
			cp := proj.Changed.Clone()
			cp.PathsRef = ""
			proj.Changed = cp
		}
		var note string
		if out.Status == api.WorkerMergeStatusMerged {
			note = fmt.Sprintf("promotion succeeded and changes are landed, but complete receipt spill could not be written (%s)", cause)
		} else {
			note = fmt.Sprintf("partial promotion applied %d path(s) with work still pending, but complete receipt spill could not be written (%s); do not retry wholesale", len(out.Applied), cause)
		}
		if proj.Error != "" {
			proj.Error = runeclamp.Clamp(proj.Error+"; "+note, 300)
		} else {
			proj.Error = runeclamp.Clamp(note, 300)
		}
		proj = refitOverlayToolResult(proj)
		return proj, nil
	}

	// Preview or uncommitted promote: remove any half-written file from this call
	// and surface a bounded actionable error instead of an unreachable summary.
	if wroteJSONHere && proj.SpillPath != "" {
		_ = os.Remove(tooloutput.DiskPath(hostDataDir, proj.SpillPath))
	}
	return OverlayToolResult{}, fmt.Errorf("overlay assessment detail could not be written (%s); narrow the preview with path=\"<folder or file>\"", cause)
}

func spillWriteFailureSummary(jsonErr, pathsErr error) string {
	switch {
	case jsonErr != nil && pathsErr != nil:
		return runeclamp.Clamp(fmt.Sprintf("json spill: %v; paths manifest: %v", jsonErr, pathsErr), 200)
	case jsonErr != nil:
		return runeclamp.Clamp(fmt.Sprintf("json spill: %v", jsonErr), 200)
	default:
		return runeclamp.Clamp(fmt.Sprintf("paths manifest: %v", pathsErr), 200)
	}
}

func refitOverlayToolResult(proj OverlayToolResult) OverlayToolResult {
	fits := func(p OverlayToolResult) bool {
		raw, err := json.Marshal(p)
		return err == nil && len(raw) <= MaxOverlayResultBytes
	}
	if fits(proj) {
		return proj
	}
	for len(proj.ReadyResolutions) > 0 && !fits(proj) {
		proj.ReadyResolutions = proj.ReadyResolutions[:len(proj.ReadyResolutions)-1]
		proj.ReadyResolutionsOmitted++
	}
	for len(proj.ConflictDigest) > 0 && !fits(proj) {
		proj.ConflictDigest = proj.ConflictDigest[:len(proj.ConflictDigest)-1]
		proj.ConflictDigestOmitted++
	}
	for len(proj.NotClean) > 0 && !fits(proj) {
		proj.NotClean = proj.NotClean[:len(proj.NotClean)-1]
		proj.NotCleanOmitted++
	}
	if proj.Changed != nil && !fits(proj) {
		cp := proj.Changed.Clone()
		for len(cp.Sample) > 0 && !fits(proj) {
			cp.Sample = cp.Sample[:len(cp.Sample)-1]
			cp.Omitted++
			proj.Changed = cp
		}
		for len(cp.Groups) > 0 && !fits(proj) {
			last := cp.Groups[len(cp.Groups)-1]
			cp.Groups = cp.Groups[:len(cp.Groups)-1]
			cp.GroupsOmitted++
			cp.GroupsOmittedFiles += last.Files
			proj.Changed = cp
		}
	}
	for len(proj.OverlapOverlayIDs) > 0 && !fits(proj) {
		proj.OverlapOverlayIDs = proj.OverlapOverlayIDs[:len(proj.OverlapOverlayIDs)-1]
		proj.OverlapOverlayIDsOmitted++
	}
	for len(proj.BlockedBy) > 0 && !fits(proj) {
		proj.BlockedBy = proj.BlockedBy[:len(proj.BlockedBy)-1]
		proj.BlockedByOmitted++
	}
	for len(proj.PromoteAfter) > 0 && !fits(proj) {
		proj.PromoteAfter = proj.PromoteAfter[:len(proj.PromoteAfter)-1]
		proj.PromoteAfterOmitted++
	}
	if proj.SourceEvidence != nil && !fits(proj) {
		for len(proj.SourceEvidence.EvidenceRefs) > 0 && !fits(proj) {
			proj.SourceEvidence.EvidenceRefs = proj.SourceEvidence.EvidenceRefs[:len(proj.SourceEvidence.EvidenceRefs)-1]
			proj.SourceEvidenceRefsOmitted++
		}
	}
	for len(proj.Error) > 64 && !fits(proj) {
		proj.Error = runeclamp.Clamp(proj.Error, len(proj.Error)/2)
	}
	return proj
}

func hasOverlayOmission(p OverlayToolResult) bool {
	if p.PromoteAfterOmitted > 0 || p.BlockedByOmitted > 0 || p.OverlapOverlayIDsOmitted > 0 || p.SourceEvidenceRefsOmitted > 0 {
		return true
	}
	if p.Changed != nil && (p.Changed.Omitted > 0 || p.Changed.GroupsOmitted > 0 || p.Changed.GroupsOmittedFiles > 0) {
		return true
	}
	return p.NotCleanOmitted > 0 || p.ConflictDigestOmitted > 0 || p.ReadyResolutionsOmitted > 0
}

func shrinkPriority1ToFit(proj OverlayToolResult, applySpill func(OverlayToolResult) OverlayToolResult) OverlayToolResult {
	fits := func(p OverlayToolResult) bool {
		raw, err := json.Marshal(applySpill(p))
		return err == nil && len(raw) <= MaxOverlayResultBytes
	}
	if fits(proj) {
		return proj
	}
	for len(proj.OverlapOverlayIDs) > 0 && !fits(proj) {
		proj.OverlapOverlayIDs = proj.OverlapOverlayIDs[:len(proj.OverlapOverlayIDs)-1]
		proj.OverlapOverlayIDsOmitted++
	}
	for len(proj.BlockedBy) > 0 && !fits(proj) {
		proj.BlockedBy = proj.BlockedBy[:len(proj.BlockedBy)-1]
		proj.BlockedByOmitted++
	}
	for len(proj.PromoteAfter) > 0 && !fits(proj) {
		proj.PromoteAfter = proj.PromoteAfter[:len(proj.PromoteAfter)-1]
		proj.PromoteAfterOmitted++
	}
	if proj.SourceEvidence != nil && !fits(proj) {
		for len(proj.SourceEvidence.EvidenceRefs) > 0 && !fits(proj) {
			proj.SourceEvidence.EvidenceRefs = proj.SourceEvidence.EvidenceRefs[:len(proj.SourceEvidence.EvidenceRefs)-1]
			proj.SourceEvidenceRefsOmitted++
		}
	}
	return proj
}

func capHandleList(in []string, max int) ([]string, int) {
	if len(in) == 0 {
		return nil, 0
	}
	if len(in) <= max {
		return append([]string(nil), in...), 0
	}
	return append([]string(nil), in[:max]...), len(in) - max
}

func cloneSourceEvidence(ev *api.WorkerSourceEvidence) *api.WorkerSourceEvidence {
	if ev == nil {
		return nil
	}
	cp := *ev
	if len(ev.EvidenceRefs) > 0 {
		cp.EvidenceRefs = append([]string(nil), ev.EvidenceRefs...)
	}
	return &cp
}

func effectivePathStatuses(out api.WorkerMergeResult) []api.WorkerPromotePathStatus {
	if len(out.PathStatus) > 0 {
		return out.PathStatus
	}
	byPath := make(map[string]api.WorkerPromotePathStatus)
	for _, p := range out.CleanPaths {
		if p != "" {
			byPath[p] = api.WorkerPromotePathStatus{Path: p, Status: api.WorkerPromotePathOutcomeClean}
		}
	}
	for _, c := range out.Conflicts {
		if c.Path != "" {
			byPath[c.Path] = api.WorkerPromotePathStatus{
				Path:         c.Path,
				Status:       api.WorkerPromotePathOutcomeConflict,
				HunkCount:    len(c.Hunks),
				ConflictTier: c.ConflictTier,
			}
		}
	}
	for _, p := range out.Applied {
		if p != "" {
			byPath[p] = api.WorkerPromotePathStatus{Path: p, Status: api.WorkerPromotePathOutcomeApplied}
		}
	}
	if len(byPath) == 0 {
		return nil
	}
	rows := make([]api.WorkerPromotePathStatus, 0, len(byPath))
	for _, row := range byPath {
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Path < rows[j].Path })
	return rows
}

func buildStatusCountsByKind(
	statuses []api.WorkerPromotePathStatus,
	entries []workercompletion.ChangedEntry,
) (all, files, dirs map[api.WorkerPromotePathOutcome]int) {
	if len(statuses) == 0 {
		return nil, nil, nil
	}
	kindByPath := make(map[string]workercompletion.ChangedEntryKind, len(entries))
	for _, e := range entries {
		kind := e.Kind
		if kind == "" {
			kind = workercompletion.ChangedEntryKindFile
		}
		kindByPath[e.Path] = kind
	}
	all = make(map[api.WorkerPromotePathOutcome]int)
	for _, row := range statuses {
		all[row.Status]++
		if kindByPath[row.Path] == workercompletion.ChangedEntryKindDirectory {
			if dirs == nil {
				dirs = make(map[api.WorkerPromotePathOutcome]int)
			}
			dirs[row.Status]++
		} else {
			if files == nil {
				files = make(map[api.WorkerPromotePathOutcome]int)
			}
			files[row.Status]++
		}
	}
	return all, files, dirs
}

func buildNotCleanCandidates(statuses []api.WorkerPromotePathStatus) []api.WorkerPromotePathStatus {
	if len(statuses) == 0 {
		return nil
	}
	var conflicts, others []api.WorkerPromotePathStatus
	for _, row := range statuses {
		if isSettledOrCleanOutcome(row.Status) {
			continue
		}
		if row.Status == api.WorkerPromotePathOutcomeConflict {
			conflicts = append(conflicts, row)
		} else {
			others = append(others, row)
		}
	}
	if len(conflicts) == 0 && len(others) == 0 {
		return nil
	}
	return append(conflicts, others...)
}

func buildNonCleanReadyCandidates(resolutions []api.WorkerReadyResolution) []api.WorkerReadyResolution {
	if len(resolutions) == 0 {
		return nil
	}
	var out []api.WorkerReadyResolution
	for _, r := range resolutions {
		if isSettledOrCleanOutcome(r.Status) {
			continue
		}
		out = append(out, r)
	}
	return out
}

func effectiveChangedEntries(out api.WorkerMergeResult, statuses []api.WorkerPromotePathStatus) []workercompletion.ChangedEntry {
	if len(out.ChangedEntries) > 0 {
		entries := make([]workercompletion.ChangedEntry, 0, len(out.ChangedEntries))
		for _, e := range out.ChangedEntries {
			kind := workercompletion.ChangedEntryKind(e.Kind)
			if kind == "" {
				kind = workercompletion.ChangedEntryKindFile
			}
			entries = append(entries, workercompletion.ChangedEntry{
				Path:    e.Path,
				Kind:    kind,
				Deleted: e.Deleted,
			})
		}
		return entries
	}
	if len(statuses) > 0 {
		entries := make([]workercompletion.ChangedEntry, 0, len(statuses))
		for _, s := range statuses {
			entries = append(entries, workercompletion.ChangedEntry{
				Path: s.Path,
				Kind: workercompletion.ChangedEntryKindFile,
			})
		}
		return entries
	}
	return workercompletion.ChangedEntriesFromPaths(out.Paths)
}

func buildPromotePathManifestRows(
	statuses []api.WorkerPromotePathStatus,
	entries []workercompletion.ChangedEntry,
	suggested []string,
) []PromotePathManifestRow {
	kindByPath := make(map[string]workercompletion.ChangedEntryKind, len(entries))
	for _, e := range entries {
		kind := e.Kind
		if kind == "" {
			kind = workercompletion.ChangedEntryKindFile
		}
		kindByPath[e.Path] = kind
	}
	if len(statuses) > 0 {
		rows := make([]PromotePathManifestRow, 0, len(statuses))
		for _, s := range statuses {
			kind, ok := kindByPath[s.Path]
			if !ok {
				kind = workercompletion.ChangedEntryKindFile
			}
			rows = append(rows, PromotePathManifestRow{
				Outcome: s.Status,
				Kind:    kind,
				InScope: workercompletion.MatchesSuggestedPath(s.Path, suggested),
				Path:    s.Path,
			})
		}
		return rows
	}
	if len(entries) == 0 {
		return nil
	}
	rows := make([]PromotePathManifestRow, 0, len(entries))
	for _, e := range entries {
		kind := e.Kind
		if kind == "" {
			kind = workercompletion.ChangedEntryKindFile
		}
		rows = append(rows, PromotePathManifestRow{
			Outcome: api.WorkerPromotePathOutcomeClean,
			Kind:    kind,
			InScope: workercompletion.MatchesSuggestedPath(e.Path, suggested),
			Path:    e.Path,
		})
	}
	return rows
}

// EncodePromoteManifestPath reversibly escapes the delimiter, line endings,
// and escape character so every accepted path occupies one physical line and
// round-trips losslessly in promote-spills/<id>.paths.
func EncodePromoteManifestPath(p string) string {
	var b strings.Builder
	b.Grow(len(p))
	for i := 0; i < len(p); i++ {
		switch p[i] {
		case '\\':
			b.WriteString(`\\`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		default:
			b.WriteByte(p[i])
		}
	}
	return b.String()
}

// DecodePromoteManifestPath reverses EncodePromoteManifestPath.
func DecodePromoteManifestPath(s string) (string, error) {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			b.WriteByte(s[i])
			continue
		}
		i++
		if i >= len(s) {
			return "", fmt.Errorf("dangling escape in promote path manifest")
		}
		switch s[i] {
		case '\\':
			b.WriteByte('\\')
		case 't':
			b.WriteByte('\t')
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		default:
			return "", fmt.Errorf("unknown escape \\%c in promote path manifest", s[i])
		}
	}
	return b.String(), nil
}

// FormatPromotePathsManifest formats rows as one physical line per entry:
// outcome\tkind\tin_scope\tescaped_path\n.
func FormatPromotePathsManifest(rows []PromotePathManifestRow) string {
	var b strings.Builder
	for _, r := range rows {
		inScope := "0"
		if r.InScope {
			inScope = "1"
		}
		kind := r.Kind
		if kind == "" {
			kind = workercompletion.ChangedEntryKindFile
		}
		b.WriteString(string(r.Outcome))
		b.WriteByte('\t')
		b.WriteString(string(kind))
		b.WriteByte('\t')
		b.WriteString(inScope)
		b.WriteByte('\t')
		b.WriteString(EncodePromoteManifestPath(r.Path))
		b.WriteByte('\n')
	}
	return b.String()
}

// ParsePromotePathsManifest parses a promote-spills/<id>.paths manifest.
func ParsePromotePathsManifest(raw string) ([]PromotePathManifestRow, error) {
	if raw == "" {
		return nil, nil
	}
	lines := strings.Split(strings.TrimSuffix(raw, "\n"), "\n")
	rows := make([]PromotePathManifestRow, 0, len(lines))
	for i, line := range lines {
		parts := strings.Split(line, "\t")
		if len(parts) != 4 {
			return nil, fmt.Errorf("manifest line %d: expected 4 tab-separated fields, got %d", i+1, len(parts))
		}
		if parts[2] != "0" && parts[2] != "1" {
			return nil, fmt.Errorf("manifest line %d: invalid in_scope %q", i+1, parts[2])
		}
		decoded, err := DecodePromoteManifestPath(parts[3])
		if err != nil {
			return nil, fmt.Errorf("manifest line %d: %w", i+1, err)
		}
		rows = append(rows, PromotePathManifestRow{
			Outcome: api.WorkerPromotePathOutcome(parts[0]),
			Kind:    workercompletion.ChangedEntryKind(parts[1]),
			InScope: parts[2] == "1",
			Path:    decoded,
		})
	}
	return rows, nil
}

// WritePromoteSpillPaths persists the line-per-path manifest beside the JSON spill.
func WritePromoteSpillPaths(hostDataDir, overlayID string, rows []PromotePathManifestRow) (string, error) {
	return WritePromoteSpillPathsWithCap(hostDataDir, overlayID, rows, 0)
}

// WritePromoteSpillPathsWithCap persists the line-per-path manifest with an optional byte cap override.
func WritePromoteSpillPathsWithCap(hostDataDir, overlayID string, rows []PromotePathManifestRow, maxSpillBytes int) (string, error) {
	hostDataDir = strings.TrimSpace(hostDataDir)
	overlayID = strings.TrimSpace(overlayID)
	if hostDataDir == "" || overlayID == "" {
		return "", nil
	}
	rel := tooloutput.PromoteSpillPathsRelPath(overlayID)
	raw := []byte(FormatPromotePathsManifest(rows))
	if tooloutput.SpillFileTooLarge(len(raw), maxSpillBytes) {
		return "", fmt.Errorf("promote paths manifest exceeds %d byte cap", tooloutput.EffectiveMaxSpillFileBytes(maxSpillBytes))
	}
	abs := filepath.Join(hostDataDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
		return "", err
	}
	if _, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: hostDataDir, Rel: filepath.FromSlash(rel)},
		Source:   bytes.NewReader(raw),
		Mode:     0o600,
		DirMode:  0o750,
	}); err != nil {
		return "", err
	}
	return rel, nil
}

// BoundRejectPathList bounds a promote rejection path list to at most
// MaxRejectPathList (24) paths and MaxRejectPathListBytes (2,048 bytes) (I11).
func BoundRejectPathList(paths []string) (sample []string, omitted int) {
	if len(paths) == 0 {
		return nil, 0
	}
	sample = make([]string, 0, min(len(paths), MaxRejectPathList))
	joinedBytes := 0
	for _, p := range paths {
		if len(sample) >= MaxRejectPathList {
			break
		}
		addLen := len(p)
		if len(sample) > 0 {
			addLen += 2 // ", "
		}
		if joinedBytes+addLen > MaxRejectPathListBytes {
			continue
		}
		cand := append(sample[:len(sample):len(sample)], p)
		raw, err := json.Marshal(cand)
		if err != nil || len(raw) > MaxRejectPathListBytes {
			continue
		}
		sample = cand
		joinedBytes += addLen
	}
	omitted = len(paths) - len(sample)
	if len(sample) == 0 {
		return nil, omitted
	}
	return sample, omitted
}

func overlayChangedEntriesFromCompletion(entries []workercompletion.ChangedEntry, covered []string) []api.OverlayChangedEntry {
	if len(entries) == 0 {
		return nil
	}
	var coveredSet map[string]struct{}
	if len(covered) > 0 {
		coveredSet = make(map[string]struct{}, len(covered))
		for _, p := range covered {
			coveredSet[p] = struct{}{}
		}
	}
	out := make([]api.OverlayChangedEntry, 0, len(entries))
	for _, e := range entries {
		if coveredSet != nil {
			if _, ok := coveredSet[e.Path]; !ok {
				continue
			}
		}
		out = append(out, api.OverlayChangedEntry{
			Path:    e.Path,
			Kind:    string(e.Kind),
			Deleted: e.Deleted,
		})
	}
	return out
}

func taskSuggestedPaths(task *api.WorkerTask) []string {
	if task == nil || task.Scope == nil {
		return nil
	}
	return append([]string(nil), task.Scope.Normalized().Paths...)
}

func normalizeOverlayFilterPath(raw string) string {
	p := filepath.ToSlash(strings.TrimSpace(raw))
	for strings.HasPrefix(p, "./") {
		p = strings.TrimPrefix(p, "./")
	}
	p = strings.TrimRight(p, "/")
	if p == "" || p == "." {
		return ""
	}
	return p
}

func detectPreviewFilterFolder(requested []string, selected []string) string {
	if len(requested) != 1 || len(selected) == 0 {
		return ""
	}
	filter := normalizeOverlayFilterPath(requested[0])
	if filter == "" {
		return ""
	}
	prefix := filter + "/"
	for _, p := range selected {
		if strings.HasPrefix(p, prefix) {
			return filter
		}
	}
	return ""
}
