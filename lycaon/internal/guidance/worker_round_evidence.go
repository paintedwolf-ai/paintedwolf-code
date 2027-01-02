package guidance

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/textfile"
)

// UncheckableObservation records an earlier session file observation that
// left the merged ledger because the file is gone or could not be checked.
type UncheckableObservation struct {
	Handle string
	Path   string
	Gone   bool
	Reason string
}

type earlierFileState uint8

const (
	earlierFilePresent earlierFileState = iota
	earlierFileGone
	earlierFileUncheckable
)

// MergeWorkerRoundEvidence combines the current round's ledger with earlier
// observations from the same worker's own session. Web pages, command results,
// and database record reads remain valid from their time. Earlier file
// observations are kept only when the file on disk still agrees with what was
// observed; handles from other workers are never included. An earlier file
// observation that is gone or cannot be checked leaves the merged ledger, with
// its reason returned beside it so only a citation that rests on it is refused.
func MergeWorkerRoundEvidence(roots evidence.CitationRoots, round, session evidence.Ledger) (evidence.Ledger, []UncheckableObservation) {
	if len(session.Handles) == 0 {
		return round, nil
	}
	roots = session.WithOwnFolders(round.WithOwnFolders(roots))
	records := make([]evidence.Record, 0, len(round.Handles)+len(session.Handles))
	for _, rec := range round.Handles {
		records = append(records, rec)
	}
	hasDiskRoots := strings.TrimSpace(roots.ProjectDir) != "" || len(roots.Roots) > 0 || len(roots.Checkout) > 0 ||
		strings.TrimSpace(roots.Areas.Scratch) != "" || strings.TrimSpace(roots.Areas.Output) != ""
	var unavailable []UncheckableObservation
	for _, handle := range evidence.HandlesSorted(session) {
		rec := session.Handles[handle]
		if _, inRound := round.Handles[handle]; inRound {
			continue
		}
		if evidence.IsLegNamespacedHandle(handle) {
			continue
		}
		valid, dropped := earlierRecordStillValid(roots, hasDiskRoots, rec)
		if dropped != nil {
			unavailable = append(unavailable, *dropped)
			continue
		}
		if !valid {
			continue
		}
		records = append(records, rec)
	}
	merged := evidence.AssembleLedger(records)
	merged.KeepOwnWrites(session)
	merged.KeepOwnWrites(round)
	return merged, unavailable
}

func earlierRecordStillValid(roots evidence.CitationRoots, hasDiskRoots bool, rec evidence.Record) (bool, *UncheckableObservation) {
	if rec.SourceDelivery != nil {
		if _, _, isRecord := evidence.ParseRecordSourcePin(rec.SourceDelivery.Source.SourceID); isRecord {
			return true, nil
		}
		path := strings.TrimSpace(rec.Path)
		if path == "" || !hasDiskRoots {
			return true, nil
		}
		display, data, state, reason := readEarlierFile(roots, path)
		switch state {
		case earlierFileGone:
			return false, &UncheckableObservation{Handle: rec.Handle, Path: path, Gone: true, Reason: reason}
		case earlierFileUncheckable:
			return false, &UncheckableObservation{Handle: rec.Handle, Path: path, Reason: reason}
		}
		if pin := rec.SourceDelivery.Source.SHA256; pin != "" {
			sum := sha256.Sum256(data)
			return hex.EncodeToString(sum[:]) == pin, nil
		}
		return earlierBodyStillMatches(display, string(data), rec), nil
	}
	if rec.Kind == "read" || evidence.RecordShape(rec) == evidence.ShapeFileRegion {
		path := strings.TrimSpace(rec.PrimaryLedgerPath())
		if path == "" || !hasDiskRoots {
			return true, nil
		}
		display, data, state, reason := readEarlierFile(roots, path)
		switch state {
		case earlierFileGone:
			return false, &UncheckableObservation{Handle: rec.Handle, Path: path, Gone: true, Reason: reason}
		case earlierFileUncheckable:
			return false, &UncheckableObservation{Handle: rec.Handle, Path: path, Reason: reason}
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
// a present file, a missing file (including missing subfolders and ENOTDIR when
// a parent folder became a file), and an uncheckable observation.
func readEarlierFile(roots evidence.CitationRoots, citedPath string) (display string, data []byte, state earlierFileState, reason string) {
	roots = roots.Present()
	token := evidence.NormalizeLedgerPath(citedPath)
	if token == "" {
		return "", nil, earlierFileGone, "file no longer exists"
	}
	if area, rel, own := projectroot.SessionAddress(token); own {
		areaDir := roots.Areas.Dir(area)
		if areaDir == "" || rel == "" {
			return "", nil, earlierFileUncheckable, "session area unavailable"
		}
		abs, err := projectroot.SessionPath(areaDir, rel)
		if err != nil {
			return "", nil, earlierFileUncheckable, "session area unavailable"
		}
		cleanArea := filepath.Clean(areaDir)
		relPath, relErr := filepath.Rel(cleanArea, filepath.Clean(abs))
		if relErr != nil || relPath == "." || !filepath.IsLocal(relPath) {
			return "", nil, earlierFileUncheckable, "session area unavailable"
		}
		readRoot, openErr := fseffect.OpenReadRoot(cleanArea)
		if openErr != nil {
			return "", nil, earlierFileUncheckable, "folder could not be opened: " + fspath.UnreadReason(openErr)
		}
		f, fErr := readRoot.Open(relPath)
		_ = readRoot.Close()
		if fErr != nil {
			if fspath.Gone(fErr) {
				return "", nil, earlierFileGone, "file no longer exists"
			}
			return "", nil, earlierFileUncheckable, fspath.UnreadReason(fErr)
		}
		b, readReason, ok := readBoundedTreeVerifyHandleWithReason(f)
		_ = f.Close()
		if !ok {
			return "", nil, earlierFileUncheckable, readReason
		}
		return token, b, earlierFilePresent, ""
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
		} else if leads := projectroot.LeadsTo(roots.Roots, roots.ActiveRootID, token); leads != "" {
			cleanLeads := filepath.Clean(leads)
			for _, root := range roots.Roots {
				cleanRoot := filepath.Clean(root.Path)
				if rel, relErr := filepath.Rel(cleanRoot, cleanLeads); relErr == nil && rel != "." && filepath.IsLocal(rel) {
					candidates = append(candidates, rootCandidate{
						rootDir: cleanRoot,
						rel:     rel,
						display: projectroot.Qualify(roots.Roots, roots.ActiveRootID, root, cleanLeads),
					})
					break
				}
			}
		}
	} else if dir := strings.TrimSpace(roots.ProjectDir); dir != "" {
		if _, rel, ok := evidence.ResolveCitationAbs(dir, token); ok {
			candidates = append(candidates, rootCandidate{
				rootDir: filepath.Clean(dir),
				rel:     rel,
				display: rel,
			})
		} else if !strings.HasPrefix(token, "@") && !strings.HasPrefix(token, "/") {
			if rel := filepath.Clean(filepath.FromSlash(token)); rel != "." && filepath.IsLocal(rel) {
				candidates = append(candidates, rootCandidate{
					rootDir: filepath.Clean(dir),
					rel:     rel,
					display: filepath.ToSlash(rel),
				})
			}
		}
	}
	if len(candidates) == 0 {
		return "", nil, earlierFileUncheckable, "project folder is no longer attached"
	}
	for _, cand := range candidates {
		readRoot, openErr := fseffect.OpenReadRoot(cand.rootDir)
		if openErr != nil {
			return "", nil, earlierFileUncheckable, "folder could not be opened: " + fspath.UnreadReason(openErr)
		}
		f, fErr := readRoot.Open(cand.rel)
		_ = readRoot.Close()
		if fErr != nil {
			if fspath.Gone(fErr) {
				return "", nil, earlierFileGone, "file no longer exists"
			}
			return "", nil, earlierFileUncheckable, fspath.UnreadReason(fErr)
		}
		b, readReason, ok := readBoundedTreeVerifyHandleWithReason(f)
		_ = f.Close()
		if !ok {
			return "", nil, earlierFileUncheckable, readReason
		}
		return cand.display, b, earlierFilePresent, ""
	}
	return "", nil, earlierFileGone, "file no longer exists"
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
