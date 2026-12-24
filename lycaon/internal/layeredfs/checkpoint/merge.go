package checkpoint

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// ConflictKind classifies a promotion conflict requiring manual or policy resolution.
type ConflictKind string

const (
	ConflictMissingExactBase  ConflictKind = "missing_exact_base"
	ConflictInvalidBaseDigest ConflictKind = "invalid_base_digest"
	ConflictAmbiguousBase     ConflictKind = "ambiguous_base"
	ConflictContentOverlap    ConflictKind = "content_overlap"
	ConflictModifyDelete      ConflictKind = "modify_delete"
	ConflictAddAddDifference  ConflictKind = "add_add_difference"
	ConflictDirectoryReplaced ConflictKind = "directory_replacement_conflict"
	ConflictTypeMismatch      ConflictKind = "type_mismatch"
	ConflictSharedTarget      ConflictKind = "shared_target"
)

// ResolutionChoice identifies a supported manual resolution strategy for a PromotionConflict.
type ResolutionChoice string

const (
	ResolutionKeepTarget  ResolutionChoice = "keep_target"
	ResolutionApplyWorker ResolutionChoice = "apply_worker"
	ResolutionManualBytes ResolutionChoice = "manual_bytes"
)

// ConflictResolution supplies an explicit operator/reviewer decision for a conflicted path.
type ConflictResolution struct {
	Path        layeredfs.QualifiedPath `json:"path"`
	Choice      ResolutionChoice        `json:"choice"`
	ManualBytes []byte                  `json:"manual_bytes,omitempty"`
}

// PromotionConflict records recoverable conflict evidence and supported resolutions.
type PromotionConflict struct {
	Path                 layeredfs.QualifiedPath   `json:"path"`
	Kind                 ConflictKind              `json:"kind"`
	Message              string                    `json:"message"`
	Base                 layeredfs.BaseCapture     `json:"base"`
	CandidateBases       []layeredfs.BaseCapture   `json:"candidate_bases,omitempty"`
	TargetObservation    TargetObservation         `json:"target_observation"`
	WorkerFinal          layeredfs.ChangeFinalAttr `json:"worker_final"`
	AmbiguousOutputs     [][]byte                  `json:"ambiguous_outputs,omitempty"`
	SupportedResolutions []ResolutionChoice        `json:"supported_resolutions"`
}

func defaultResolutions() []ResolutionChoice {
	return []ResolutionChoice{
		ResolutionKeepTarget,
		ResolutionApplyWorker,
		ResolutionManualBytes,
	}
}

// ThreeWayMergeLines performs a deterministic line-based 3-way merge of base, target, and worker.
// It returns (mergedBytes, true) when changes do not overlap, or (nil, false) on conflict.
func ThreeWayMergeLines(base, target, worker []byte) ([]byte, bool) {
	if bytes.Equal(base, target) {
		return append([]byte(nil), worker...), true
	}
	if bytes.Equal(base, worker) || bytes.Equal(target, worker) {
		return append([]byte(nil), target...), true
	}
	bLines := splitLinesKeepTerm(string(base))
	tLines := splitLinesKeepTerm(string(target))
	wLines := splitLinesKeepTerm(string(worker))

	tEdits := diffLineAnchored(bLines, tLines)
	wEdits := diffLineAnchored(bLines, wLines)
	return combineLineEdits(bLines, tEdits, wEdits)
}

type lineEdit struct {
	startIdx int
	endIdx   int
	repl     []string
}

func diffLineAnchored(base, mod []string) []lineEdit {
	if len(base) == 0 {
		if len(mod) == 0 {
			return nil
		}
		return []lineEdit{{startIdx: 0, endIdx: 0, repl: mod}}
	}
	// Map unique anchor lines in base and mod for clean non-overlapping hunk extraction.
	bAnchors, mAnchors := findSharedUniqueAnchors(base, mod)
	var edits []lineEdit
	bPos, mPos := 0, 0
	for i := 0; i < len(bAnchors); i++ {
		bIdx, mIdx := bAnchors[i], mAnchors[i]
		if ed, ok := trimmedLineEdit(base, mod, bPos, bIdx, mPos, mIdx); ok {
			edits = append(edits, ed)
		}
		bPos = bIdx + 1
		mPos = mIdx + 1
	}
	if ed, ok := trimmedLineEdit(base, mod, bPos, len(base), mPos, len(mod)); ok {
		edits = append(edits, ed)
	}
	return edits
}

func trimmedLineEdit(base, mod []string, bStart, bEnd, mStart, mEnd int) (lineEdit, bool) {
	for bStart < bEnd && mStart < mEnd && base[bStart] == mod[mStart] {
		bStart++
		mStart++
	}
	for bEnd > bStart && mEnd > mStart && base[bEnd-1] == mod[mEnd-1] {
		bEnd--
		mEnd--
	}
	if bStart == bEnd && mStart == mEnd {
		return lineEdit{}, false
	}
	return lineEdit{
		startIdx: bStart,
		endIdx:   bEnd,
		repl:     append([]string(nil), mod[mStart:mEnd]...),
	}, true
}

func findSharedUniqueAnchors(base, mod []string) ([]int, []int) {
	n, m := len(base), len(mod)
	dp := make([][]int, n+1)
	for i := range dp {
		dp[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if base[i] == mod[j] {
				dp[i][j] = 1 + dp[i+1][j+1]
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}
	var bOut, mOut []int
	for i, j := 0, 0; i < n && j < m; {
		if base[i] == mod[j] {
			bOut = append(bOut, i)
			mOut = append(mOut, j)
			i++
			j++
		} else if dp[i+1][j] >= dp[i][j+1] {
			i++
		} else {
			j++
		}
	}
	return bOut, mOut
}

func combineLineEdits(base []string, tEdits, wEdits []lineEdit) ([]byte, bool) {
	var out []string
	bPos, ti, wi := 0, 0, 0
	for ti < len(tEdits) || wi < len(wEdits) {
		var nextT, nextW *lineEdit
		if ti < len(tEdits) {
			nextT = &tEdits[ti]
		}
		if wi < len(wEdits) {
			nextW = &wEdits[wi]
		}
		if nextT != nil && nextW != nil && editsOverlap(*nextT, *nextW) {
			if nextT.startIdx == nextW.startIdx && nextT.endIdx == nextW.endIdx && slicesEqual(nextT.repl, nextW.repl) {
				out = append(out, base[bPos:nextT.startIdx]...)
				out = append(out, nextT.repl...)
				bPos = nextT.endIdx
				ti++
				wi++
				continue
			}
			return nil, false
		}
		if nextW == nil || (nextT != nil && nextT.startIdx < nextW.startIdx) {
			out = append(out, base[bPos:nextT.startIdx]...)
			out = append(out, nextT.repl...)
			bPos = nextT.endIdx
			ti++
		} else {
			out = append(out, base[bPos:nextW.startIdx]...)
			out = append(out, nextW.repl...)
			bPos = nextW.endIdx
			wi++
		}
	}
	out = append(out, base[bPos:]...)
	return []byte(strings.Join(out, "")), true
}

func editsOverlap(a, b lineEdit) bool {
	if a.startIdx == b.startIdx && a.endIdx == b.endIdx {
		return true
	}
	aEnd := a.endIdx
	bEnd := b.endIdx
	if a.startIdx == aEnd && b.startIdx == bEnd {
		return a.startIdx == b.startIdx
	}
	if a.startIdx == aEnd {
		return a.startIdx >= b.startIdx && a.startIdx <= bEnd
	}
	if b.startIdx == bEnd {
		return b.startIdx >= a.startIdx && b.startIdx <= aEnd
	}
	return a.startIdx < bEnd && b.startIdx < aEnd
}

func splitLinesKeepTerm(s string) []string {
	if s == "" {
		return nil
	}
	var lines []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			lines = append(lines, s[start:i+1])
			start = i + 1
		}
	}
	if start < len(s) {
		lines = append(lines, s[start:])
	}
	return lines
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func targetMatchesBase(cur TargetObservation, base layeredfs.BaseCapture) bool {
	if cur.Kind != base.Kind {
		return false
	}
	switch base.Kind {
	case layeredfs.EntryAbsent, layeredfs.EntryDirectory:
		return true
	case layeredfs.EntryRegular:
		return cur.SHA256 == base.SHA256 && cur.Size == base.Size
	case layeredfs.EntrySymlink:
		return cur.LinkTarget == base.LinkTarget
	default:
		return false
	}
}

func newConflict(entry ManifestEntry, cur TargetObservation, kind ConflictKind, msg string) *PromotionConflict {
	return &PromotionConflict{
		Path:                 entry.Path,
		Kind:                 kind,
		Message:              msg,
		Base:                 entry.Base,
		TargetObservation:    cur,
		WorkerFinal:          entry.Final,
		SupportedResolutions: defaultResolutions(),
	}
}

type evaluatedEntry struct {
	entry   ManifestEntry
	current TargetObservation
}

// sharedTargetConflicts reports each path of a shared target once, naming a path it shares it with.
func sharedTargetConflicts(shared []SharedTarget, evaluated map[layeredfs.QualifiedPath]evaluatedEntry) []PromotionConflict {
	var conflicts []PromotionConflict
	seen := map[layeredfs.QualifiedPath]bool{}
	for _, target := range shared {
		for _, pair := range [][2]layeredfs.QualifiedPath{{target.First, target.Second}, {target.Second, target.First}} {
			if seen[pair[0]] {
				continue
			}
			seen[pair[0]] = true
			at := evaluated[pair[0]]
			conflict := newConflict(at.entry, at.current, ConflictSharedTarget, SharedTargetMessage(pair[1].Rel))
			conflict.SupportedResolutions = []ResolutionChoice{ResolutionKeepTarget}
			conflicts = append(conflicts, *conflict)
		}
	}
	return conflicts
}

// SharedTargetMessage explains a shared target to whoever decides which change lands.
func SharedTargetMessage(other string) string {
	return fmt.Sprintf("a linked folder makes this the same place as %s, which the result changes differently; land one of the two and drop the other", filepath.ToSlash(other))
}

func containsBytesSlice(list [][]byte, candidate []byte) bool {
	for _, item := range list {
		if bytes.Equal(item, candidate) {
			return true
		}
	}
	return false
}
