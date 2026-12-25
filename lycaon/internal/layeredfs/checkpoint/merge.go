package checkpoint

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"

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
	ConflictNotText           ConflictKind = "not_text"
	ConflictEncodingChanged   ConflictKind = "encoding_changed"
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
	Hunks                []MergeHunk               `json:"hunks,omitempty"`
}

func defaultResolutions() []ResolutionChoice {
	return []ResolutionChoice{
		ResolutionKeepTarget,
		ResolutionApplyWorker,
		ResolutionManualBytes,
	}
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

func containsBytesSlice(list [][]byte, candidate []byte) bool {
	for _, item := range list {
		if bytes.Equal(item, candidate) {
			return true
		}
	}
	return false
}
