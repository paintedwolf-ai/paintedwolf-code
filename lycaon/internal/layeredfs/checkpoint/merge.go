package checkpoint

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/textfile"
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
	ConflictUnreadableTarget  ConflictKind = "unreadable_target"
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

// ConflictSection describes one colliding region from a 3-way line merge,
// in 1-based line coordinates of the target (project) text.
// Collisions with no target lines are not emitted as sections.
type ConflictSection struct {
	StartLine int
	EndLine   int
	Base      string
	Target    string
	Worker    string
}

// PromotionConflict records recoverable conflict evidence and supported resolutions.
type PromotionConflict struct {
	Path                 layeredfs.QualifiedPath   `json:"path"`
	Kind                 ConflictKind              `json:"kind"`
	Cause                ConflictCause             `json:"cause"`
	Other                layeredfs.QualifiedPath   `json:"other,omitzero"`               // the other place the cause names
	AttributesOverlap    bool                      `json:"attributes_overlap,omitempty"` // beside the cause
	Base                 layeredfs.BaseCapture     `json:"base"`
	CandidateBases       []layeredfs.BaseCapture   `json:"candidate_bases,omitempty"`
	TargetObservation    TargetObservation         `json:"target_observation"`
	WorkerFinal          layeredfs.ChangeFinalAttr `json:"worker_final"`
	AmbiguousOutputs     [][]byte                  `json:"ambiguous_outputs,omitempty"`
	SupportedResolutions []ResolutionChoice        `json:"supported_resolutions"`
	Sections             []ConflictSection         `json:"-"`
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
	merged, _, clean := MergeLines(base, target, worker)
	return merged, clean
}

// MergeLines performs the 3-way line merge of base, target, and worker and, on conflict,
// also returns the colliding sections in 1-based target line coordinates.
// Collisions with no target lines emit no section while still returning clean=false.
func MergeLines(base, target, worker []byte) ([]byte, []ConflictSection, bool) {
	merged, sections, cause := MergeVersions(base, target, worker)
	return merged, sections, cause == ""
}

// MergeVersions is the one place that decides whether two changes of a file join. One change lands
// whatever it holds. Two are joined by the lines of their text, so each version must be text; the
// result keeps the encoding that changed. Otherwise it returns why they do not join.
func MergeVersions(base, target, worker []byte) ([]byte, []ConflictSection, ConflictCause) {
	if bytes.Equal(base, target) {
		return append([]byte(nil), worker...), nil, ""
	}
	if bytes.Equal(base, worker) || bytes.Equal(target, worker) {
		return append([]byte(nil), target...), nil, ""
	}
	b, bText := openVersionText(base)
	t, tText := openVersionText(target)
	w, wText := openVersionText(worker)
	encoding, oneEncoding := joinedEncoding(b.encoding, t.encoding, w.encoding)
	if !bText || !tText || !wText || !oneEncoding {
		return nil, nil, CauseBothChanged
	}
	bLines := splitLinesKeepTerm(b.text)
	tEdits := diffLines(bLines, splitLinesKeepTerm(t.text))
	wEdits := diffLines(bLines, splitLinesKeepTerm(w.text))
	settleSharedEdits(tEdits, wEdits)
	merged, sections, clean := combineLineEdits(bLines, tEdits, wEdits)
	if !clean {
		return nil, sections, CauseEditsOverlap
	}
	raw, err := textfile.EncodeBounded(string(merged), encoding, textfile.LimitsForRaw(2*int64(len(merged))+4))
	if err != nil {
		return nil, nil, CauseBothChanged
	}
	return raw, nil, ""
}

// versionText has no encoding when the version is empty.
type versionText struct{ text, encoding string }

func openVersionText(raw []byte) (versionText, bool) {
	if len(raw) == 0 {
		return versionText{}, true
	}
	text, detection, err := textfile.Decode(raw, textfile.LimitsForRaw(int64(len(raw))))
	return versionText{text: text, encoding: detection.Encoding}, err == nil
}

func joinedEncoding(base, target, worker string) (string, bool) {
	switch {
	case target == worker, worker == "":
		return cmp.Or(target, base, textfile.UTF8), true
	case target == "":
		return worker, true
	case base == "":
		return "", false
	case target == base:
		return worker, true
	default:
		return target, worker == base
	}
}

func combineLineEdits(base []string, tEdits, wEdits []lineEdit) ([]byte, []ConflictSection, bool) {
	var out []string
	var sections []ConflictSection
	conflict := false
	bPos, ti, wi := 0, 0, 0
	tShift := 0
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
				if !conflict {
					out = append(out, base[bPos:nextT.startIdx]...)
					out = append(out, nextT.repl...)
				}
				bPos = nextT.endIdx
				tShift += len(nextT.repl) - (nextT.endIdx - nextT.startIdx)
				ti++
				wi++
				continue
			}
			conflict = true
			t0, w0 := ti, wi
			t1, w1 := ti+1, wi+1
			for {
				grew := false
				for t1 < len(tEdits) && editsOverlap(tEdits[t1], wEdits[w1-1]) {
					t1++
					grew = true
				}
				for w1 < len(wEdits) && editsOverlap(tEdits[t1-1], wEdits[w1]) {
					w1++
					grew = true
				}
				if !grew {
					break
				}
			}
			bStart := min(tEdits[t0].startIdx, wEdits[w0].startIdx)
			bEnd := max(tEdits[t1-1].endIdx, wEdits[w1-1].endIdx)
			tStart := bStart + tShift
			for k := t0; k < t1; k++ {
				tShift += len(tEdits[k].repl) - (tEdits[k].endIdx - tEdits[k].startIdx)
			}
			tEnd := bEnd + tShift
			if tStart < tEnd {
				sections = append(sections, ConflictSection{
					StartLine: tStart + 1,
					EndLine:   tEnd,
					Base:      strings.Join(base[bStart:bEnd], ""),
					Target:    applySectionEdits(base, bStart, bEnd, tEdits[t0:t1]),
					Worker:    applySectionEdits(base, bStart, bEnd, wEdits[w0:w1]),
				})
			}
			bPos = bEnd
			ti, wi = t1, w1
			continue
		}
		if nextW == nil || (nextT != nil && nextT.startIdx < nextW.startIdx) {
			if !conflict {
				out = append(out, base[bPos:nextT.startIdx]...)
				out = append(out, nextT.repl...)
			}
			bPos = nextT.endIdx
			tShift += len(nextT.repl) - (nextT.endIdx - nextT.startIdx)
			ti++
		} else {
			if !conflict {
				out = append(out, base[bPos:nextW.startIdx]...)
				out = append(out, nextW.repl...)
			}
			bPos = nextW.endIdx
			wi++
		}
	}
	if conflict {
		return nil, sections, false
	}
	out = append(out, base[bPos:]...)
	return []byte(strings.Join(out, "")), nil, true
}

func applySectionEdits(base []string, bStart, bEnd int, edits []lineEdit) string {
	var out []string
	pos := bStart
	for _, e := range edits {
		out = append(out, base[pos:e.startIdx]...)
		out = append(out, e.repl...)
		pos = e.endIdx
	}
	out = append(out, base[pos:bEnd]...)
	return strings.Join(out, "")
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

func newConflict(entry ManifestEntry, cur TargetObservation, kind ConflictKind, cause ConflictCause) *PromotionConflict {
	return &PromotionConflict{
		Path:                 entry.Path,
		Kind:                 kind,
		Cause:                cause,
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
		for _, side := range target.Sides() {
			if seen[side.Path] {
				continue
			}
			seen[side.Path] = true
			at := evaluated[side.Path]
			conflict := newConflict(at.entry, at.current, ConflictSharedTarget, side.Cause)
			conflict.Other = side.Other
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
