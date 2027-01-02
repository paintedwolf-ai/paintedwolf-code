package guidance

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
)

// MergeWorkerRoundEvidence combines the current round's ledger with earlier
// observations from the same worker's own session. Web pages, command results,
// and database record reads remain valid from their time. Earlier file
// observations are kept only when the file on disk still agrees with what was
// observed; handles from other workers are never included.
func MergeWorkerRoundEvidence(roots evidence.CitationRoots, round, session evidence.Ledger) evidence.Ledger {
	if len(session.Handles) == 0 {
		return round
	}
	roots = session.WithOwnFolders(round.WithOwnFolders(roots))
	records := make([]evidence.Record, 0, len(round.Handles)+len(session.Handles))
	for _, rec := range round.Handles {
		records = append(records, rec)
	}
	hasDiskRoots := strings.TrimSpace(roots.ProjectDir) != "" || len(roots.Roots) > 0 || len(roots.Checkout) > 0
	for handle, rec := range session.Handles {
		if _, inRound := round.Handles[handle]; inRound {
			continue
		}
		if evidence.IsLegNamespacedHandle(handle) {
			continue
		}
		if !earlierRecordStillValid(roots, hasDiskRoots, rec) {
			continue
		}
		records = append(records, rec)
	}
	merged := evidence.AssembleLedger(records)
	merged.MergeOwnWrites(session)
	merged.MergeOwnWrites(round)
	return merged
}

func earlierRecordStillValid(roots evidence.CitationRoots, hasDiskRoots bool, rec evidence.Record) bool {
	if rec.SourceDelivery != nil {
		if _, _, isRecord := evidence.ParseRecordSourcePin(rec.SourceDelivery.Source.SourceID); isRecord {
			return true
		}
		if !hasDiskRoots || strings.TrimSpace(rec.Path) == "" {
			return true
		}
		_, data, ok := presentFile(roots, rec.Path)
		if !ok {
			return false
		}
		if pin := rec.SourceDelivery.Source.SHA256; pin != "" {
			sum := sha256.Sum256(data)
			return hex.EncodeToString(sum[:]) == pin
		}
		return true
	}
	if rec.Kind == "read" || evidence.RecordShape(rec) == evidence.ShapeFileRegion {
		path := strings.TrimSpace(rec.PrimaryLedgerPath())
		if !hasDiskRoots || path == "" {
			return true
		}
		display, data, ok := presentFile(roots, path)
		if !ok {
			return false
		}
		content := string(data)
		for _, line := range rec.Body {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" {
				continue
			}
			if colon := strings.IndexAny(trimmed, ":\t"); colon > 0 && isAllDigits(trimmed[:colon]) {
				trimmed = strings.TrimSpace(trimmed[colon+1:])
			}
			if trimmed != "" && !strings.Contains(content, trimmed) && !quotedAt(display, content, 0, trimmed) {
				return false
			}
		}
		return true
	}
	return true
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
