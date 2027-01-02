package guidance

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/textfile"
)

// MergeWorkerRoundEvidence combines the current round's ledger with earlier
// observations from the same worker's own session. Web pages, command results,
// and database record reads remain valid from their time. Earlier file
// observations are kept only when the file on disk still agrees with what was
// observed; handles from other workers are never included. An error is returned
// when a file observation cannot be checked because its root cannot be opened.
func MergeWorkerRoundEvidence(roots evidence.CitationRoots, round, session evidence.Ledger) (evidence.Ledger, error) {
	if len(session.Handles) == 0 {
		return round, nil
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
		valid, err := earlierRecordStillValid(roots, hasDiskRoots, rec)
		if err != nil {
			return evidence.Ledger{}, err
		}
		if !valid {
			continue
		}
		records = append(records, rec)
	}
	merged := evidence.AssembleLedger(records)
	merged.KeepOwnWrites(session)
	merged.KeepOwnWrites(round)
	return merged, nil
}

func earlierRecordStillValid(roots evidence.CitationRoots, hasDiskRoots bool, rec evidence.Record) (bool, error) {
	if rec.SourceDelivery != nil {
		if _, _, isRecord := evidence.ParseRecordSourcePin(rec.SourceDelivery.Source.SourceID); isRecord {
			return true, nil
		}
		path := strings.TrimSpace(rec.Path)
		if path == "" {
			return true, nil
		}
		if !hasDiskRoots {
			return false, fmt.Errorf("earlier observation of %s cannot be checked: no readable workspace root", path)
		}
		display, data, exists, err := readEarlierFile(roots, path)
		if err != nil {
			return false, err
		}
		if !exists {
			return false, nil
		}
		if pin := rec.SourceDelivery.Source.SHA256; pin != "" {
			sum := sha256.Sum256(data)
			return hex.EncodeToString(sum[:]) == pin, nil
		}
		return earlierBodyStillMatches(display, string(data), rec), nil
	}
	if rec.Kind == "read" || evidence.RecordShape(rec) == evidence.ShapeFileRegion {
		path := strings.TrimSpace(rec.PrimaryLedgerPath())
		if path == "" {
			return true, nil
		}
		if !hasDiskRoots {
			return false, fmt.Errorf("earlier observation of %s cannot be checked: no readable workspace root", path)
		}
		display, data, exists, err := readEarlierFile(roots, path)
		if err != nil {
			return false, err
		}
		if !exists {
			return false, nil
		}
		return earlierBodyStillMatches(display, string(data), rec), nil
	}
	return true, nil
}

// earlierBodyStillMatches checks each recorded line of rec.Body against the
// current file content at its recorded line number (exact line via HoldsTextAt
// when numbered, or VerifyFileRegion via quotedAt when unnumbered).
func earlierBodyStillMatches(display, content string, rec evidence.Record) bool {
	prefixed := evidence.FormatReadBodyForVerification(content)
	current := evidence.Record{Kind: "read", Shape: evidence.ShapeFileRegion, Path: display, Body: []string{prefixed}}
	if total := textfile.CountLines(content); total > 0 {
		current.LineRanges = []evidence.LineRange{{Start: 1, End: total}}
	}
	for _, entry := range rec.Body {
		for _, line := range strings.Split(entry, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" {
				continue
			}
			lineNum := 0
			text := trimmed
			if colon := strings.IndexAny(trimmed, ":\t"); colon > 0 && isAllDigits(trimmed[:colon]) {
				if n, err := strconv.Atoi(trimmed[:colon]); err == nil && n > 0 {
					lineNum = n
					text = strings.TrimSpace(trimmed[colon+1:])
				}
			}
			if text == "" {
				continue
			}
			if lineNum > 0 {
				if !evidence.HoldsTextAt(current, display, lineNum, text) {
					return false
				}
				continue
			}
			if !quotedAt(display, content, 0, text) {
				return false
			}
		}
	}
	return true
}

// readEarlierFile opens citedPath through the configured roots. It distinguishes
// a missing file (exists=false, err=nil) from an unreadable or unopenable root
// (err!=nil).
func readEarlierFile(roots evidence.CitationRoots, citedPath string) (display string, data []byte, exists bool, err error) {
	roots = roots.Present()
	token := evidence.NormalizeLedgerPath(citedPath)
	if token == "" {
		return "", nil, false, nil
	}
	if _, _, own := projectroot.SessionAddress(token); own {
		abs := evidence.AreaPath(roots.Areas, token)
		if abs == "" {
			return "", nil, false, fmt.Errorf("earlier observation of %s cannot be checked: session area unavailable", citedPath)
		}
		parent := filepath.Dir(abs)
		readRoot, openErr := fseffect.OpenReadRoot(parent)
		if openErr != nil {
			return "", nil, false, fmt.Errorf("earlier observation of %s cannot be checked: %w", citedPath, openErr)
		}
		f, fErr := readRoot.Open(filepath.Base(abs))
		_ = readRoot.Close()
		if fErr != nil {
			if errors.Is(fErr, os.ErrNotExist) {
				return "", nil, false, nil
			}
			return "", nil, false, fmt.Errorf("earlier observation of %s cannot be checked: %w", citedPath, fErr)
		}
		b, ok := readBoundedTreeVerifyHandle(f)
		_ = f.Close()
		if !ok {
			return "", nil, false, fmt.Errorf("earlier observation of %s cannot be checked: file unreadable", citedPath)
		}
		return token, b, true, nil
	}

	type rootCandidate struct {
		rootDir string
		rel     string
		display string
	}
	var candidates []rootCandidate
	if len(roots.Roots) > 0 {
		if abs, root, resolveErr := projectroot.ResolveAbs(roots.Roots, roots.ActiveRootID, token); resolveErr == nil {
			if rel, relErr := filepath.Rel(filepath.Clean(root.Path), filepath.Clean(abs)); relErr == nil && rel != "." && filepath.IsLocal(rel) {
				candidates = append(candidates, rootCandidate{
					rootDir: filepath.Clean(root.Path),
					rel:     rel,
					display: projectroot.Qualify(roots.Roots, roots.ActiveRootID, root, abs),
				})
			}
		}
	} else if dir := strings.TrimSpace(roots.ProjectDir); dir != "" {
		if _, rel, ok := evidence.ResolveCitationAbs(dir, token); ok {
			candidates = append(candidates, rootCandidate{
				rootDir: filepath.Clean(dir),
				rel:     rel,
				display: rel,
			})
		}
	}
	if len(candidates) == 0 {
		return "", nil, false, fmt.Errorf("earlier observation of %s cannot be checked: no matching root", citedPath)
	}
	for _, cand := range candidates {
		readRoot, openErr := fseffect.OpenReadRoot(cand.rootDir)
		if openErr != nil {
			return "", nil, false, fmt.Errorf("earlier observation of %s cannot be checked: %w", citedPath, openErr)
		}
		f, fErr := readRoot.Open(cand.rel)
		_ = readRoot.Close()
		if fErr != nil {
			if errors.Is(fErr, os.ErrNotExist) {
				return "", nil, false, nil
			}
			return "", nil, false, fmt.Errorf("earlier observation of %s cannot be checked: %w", citedPath, fErr)
		}
		b, ok := readBoundedTreeVerifyHandle(f)
		_ = f.Close()
		if !ok {
			return "", nil, false, fmt.Errorf("earlier observation of %s cannot be checked: file unreadable", citedPath)
		}
		return cand.display, b, true, nil
	}
	return "", nil, false, nil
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
