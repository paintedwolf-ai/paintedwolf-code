package checkpoint

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"slices"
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
	MetadataConflict     bool                      `json:"-"`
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
// Where equal lines leave the place of a change open, and the other side changes
// something in or next to one of its places, that is a conflict too.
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

	tEdits := diffLines(bLines, tLines)
	wEdits := diffLines(bLines, wLines)
	settleSharedEdits(tEdits, wEdits)
	return combineLineEdits(bLines, tEdits, wEdits)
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
			if nextT.sameAs(*nextW) {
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

// settleSharedEdits takes the place of an edit that both sides make as certain:
// it lands once, and either place gives the same text.
func settleSharedEdits(target, worker []lineEdit) {
	for ti, wi := 0, 0; ti < len(target) && wi < len(worker); {
		switch {
		case target[ti].sameAs(worker[wi]):
			target[ti].earliest, worker[wi].earliest = target[ti].startIdx, worker[wi].startIdx
			ti++
			wi++
		case target[ti].startIdx < worker[wi].startIdx || target[ti].startIdx == worker[wi].startIdx && target[ti].endIdx < worker[wi].endIdx:
			ti++
		default:
			wi++
		}
	}
}

func (e lineEdit) sameAs(other lineEdit) bool {
	return e.startIdx == other.startIdx && e.endIdx == other.endIdx && slices.Equal(e.repl, other.repl)
}

func editsOverlap(a, b lineEdit) bool {
	if a.earliest < a.startIdx || b.earliest < b.startIdx {
		return a.earliest <= b.endIdx && b.earliest <= a.endIdx
	}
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
		atFirst, atSecond := target.Messages(target.First.Rel, target.Second.Rel)
		for path, message := range map[layeredfs.QualifiedPath]string{target.First: atFirst, target.Second: atSecond} {
			if seen[path] {
				continue
			}
			seen[path] = true
			at := evaluated[path]
			conflict := newConflict(at.entry, at.current, ConflictSharedTarget, message)
			conflict.SupportedResolutions = []ResolutionChoice{ResolutionKeepTarget, ResolutionApplyWorker}
			conflicts = append(conflicts, *conflict)
		}
	}
	slices.SortFunc(conflicts, func(a, b PromotionConflict) int { return strings.Compare(pathKey(a.Path), pathKey(b.Path)) })
	return conflicts
}

func containsBytesSlice(list [][]byte, candidate []byte) bool {
	for _, item := range list {
		if bytes.Equal(item, candidate) {
			return true
		}
	}
	return false
}
