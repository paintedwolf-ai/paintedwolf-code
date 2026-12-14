package scratchexport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
)

// RecoveryReport summarizes intent-driven scratch export recovery actions.
type RecoveryReport struct {
	CompletedPublications []string
	RemovedAbandonedTemps []string
	RejectedOrphans       []string
	SkippedOtherSessions  []string
}

// Recover inspects ONLY recorded publication intents in session scratch.
// It either completes a checked ready publication (verifying staged identity,
// digest, and destination validity) or removes ONLY abandoned temporary files
// identified by a publication intent. Orphaned files without a verified match
// are never served as verified content.
func (p *Publisher) Recover(ctx context.Context, scratchRoot, sessionID string) (RecoveryReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var report RecoveryReport
	scratchRoot = strings.TrimSpace(scratchRoot)
	sessionID = strings.TrimSpace(sessionID)
	if scratchRoot == "" || sessionID == "" {
		return report, fmt.Errorf("%w: scratch root and session id are required", ErrInvalidDestination)
	}

	intentsDirAbs := filepath.Join(scratchRoot, filepath.FromSlash(intentsSubdir))
	entries, err := os.ReadDir(intentsDirAbs)
	if errors.Is(err, fs.ErrNotExist) {
		return report, nil
	}
	if err != nil {
		return report, err
	}

	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".json") {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)

	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		intentRel := intentsSubdir + "/" + name
		intent, loadErr := loadIntent(scratchRoot, intentRel)
		if loadErr != nil {
			// Corrupt intent cannot identify a safe temp file or verified destination.
			report.RejectedOrphans = append(report.RejectedOrphans, intentRel)
			_ = removeFile(scratchRoot, intentRel)
			continue
		}
		if intent.SessionID != sessionID {
			report.SkippedOtherSessions = append(report.SkippedOtherSessions, intent.IntentID)
			continue
		}
		if err := p.recoverIntent(scratchRoot, intentRel, intent, &report); err != nil {
			return report, err
		}
	}
	return report, nil
}

func (p *Publisher) recoverIntent(scratchRoot, intentRel string, intent PublicationIntent, report *RecoveryReport) error {
	if !strings.HasPrefix(intent.StagedRel, stageSubdir+"/") {
		report.RejectedOrphans = append(report.RejectedOrphans, intent.IntentID)
		return removeFile(scratchRoot, intentRel)
	}

	// Staging intent never reached ready: remove only the intent-identified temp file.
	if intent.State != intentReady || intent.StagedIdentity == "" || intent.SHA256 == "" {
		_ = removeStagedFile(scratchRoot, intent.StagedRel, "")
		if err := removeFile(scratchRoot, intentRel); err != nil {
			return err
		}
		report.RemovedAbandonedTemps = append(report.RemovedAbandonedTemps, intent.StagedRel)
		return nil
	}

	// Ready intent: check if the staged file still exists with matching identity & digest.
	stagedMatches, stagedExists := verifyFileMatchesIntent(scratchRoot, intent.StagedRel, intent.StagedIdentity, intent.Bytes, intent.SHA256)
	if stagedExists {
		if !stagedMatches {
			// Temp file was tampered or replaced; do not publish it.
			_ = removeStagedFile(scratchRoot, intent.StagedRel, intent.StagedIdentity)
			_ = removeFile(scratchRoot, intentRel)
			report.RejectedOrphans = append(report.RejectedOrphans, intent.StagedRel)
			return nil
		}
		// Destination must still be valid and unoccupied to complete checked publication.
		if _, err := PreflightDestination(scratchRoot, intent.DestRel); err != nil {
			_ = removeStagedFile(scratchRoot, intent.StagedRel, intent.StagedIdentity)
			_ = removeFile(scratchRoot, intentRel)
			report.RemovedAbandonedTemps = append(report.RemovedAbandonedTemps, intent.StagedRel)
			return nil
		}
		if err := fseffect.RelocateGuardedExistingParent(
			fseffect.Location{Root: scratchRoot, Rel: filepath.FromSlash(intent.StagedRel)},
			fseffect.Location{Root: scratchRoot, Rel: filepath.FromSlash(intent.DestRel)},
			intent.StagedIdentity,
		); err != nil {
			_ = removeStagedFile(scratchRoot, intent.StagedRel, intent.StagedIdentity)
			_ = removeFile(scratchRoot, intentRel)
			report.RemovedAbandonedTemps = append(report.RemovedAbandonedTemps, intent.StagedRel)
			return nil
		}
		version, err := verifyPublishedRegularFile(scratchRoot, intent.DestRel, intent.Bytes, intent.StagedIdentity)
		if err != nil {
			report.RejectedOrphans = append(report.RejectedOrphans, intent.DestRel)
			return removeFile(scratchRoot, intentRel)
		}
		if err := p.Provenance.Record(scratchRoot, buildOriginRecord(intent, version)); err != nil {
			return err
		}
		if err := removeFile(scratchRoot, intentRel); err != nil {
			return err
		}
		report.CompletedPublications = append(report.CompletedPublications, intent.DestRel)
		return nil
	}

	// Staged file is gone: check whether the rename already succeeded before crash.
	destMatches, _ := verifyFileMatchesIntent(scratchRoot, intent.DestRel, intent.StagedIdentity, intent.Bytes, intent.SHA256)
	if destMatches {
		version, err := verifyPublishedRegularFile(scratchRoot, intent.DestRel, intent.Bytes, intent.StagedIdentity)
		if err == nil {
			if err := p.Provenance.Record(scratchRoot, buildOriginRecord(intent, version)); err != nil {
				return err
			}
			if err := removeFile(scratchRoot, intentRel); err != nil {
				return err
			}
			report.CompletedPublications = append(report.CompletedPublications, intent.DestRel)
			return nil
		}
	}

	// Never serve an orphaned or mismatched file as verified content.
	report.RejectedOrphans = append(report.RejectedOrphans, intent.DestRel)
	return removeFile(scratchRoot, intentRel)
}

func loadIntent(scratchRoot, intentRel string) (PublicationIntent, error) {
	root, err := fseffect.OpenReadRoot(scratchRoot)
	if err != nil {
		return PublicationIntent{}, err
	}
	defer func() { _ = root.Close() }()

	f, err := root.Open(intentRel)
	if err != nil {
		return PublicationIntent{}, err
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, 4<<20))
	if err != nil {
		return PublicationIntent{}, err
	}
	var intent PublicationIntent
	if err := json.Unmarshal(data, &intent); err != nil {
		return PublicationIntent{}, err
	}
	if intent.IntentID == "" || intent.SessionID == "" || intent.DestRel == "" || intent.StagedRel == "" {
		return PublicationIntent{}, ErrProvenanceMismatch
	}
	return intent, nil
}

func verifyFileMatchesIntent(scratchRoot, relPath, expectedIdentity string, expectedBytes int64, expectedSHA string) (matches bool, exists bool) {
	root, err := fseffect.OpenReadRoot(scratchRoot)
	if err != nil {
		return false, false
	}
	defer func() { _ = root.Close() }()

	st, err := root.Stat(relPath, false, nil)
	if err != nil {
		return false, !errors.Is(err, fs.ErrNotExist)
	}
	if !st.Mode.IsRegular() || (st.POSIX && st.Links != 1) || st.Size != expectedBytes {
		return false, true
	}
	actualIdentity, err := fspath.EntryIdentity(filepath.Join(scratchRoot, filepath.FromSlash(relPath)))
	if err != nil || !fspath.SameEntryAcrossRestart(expectedIdentity, actualIdentity) {
		return false, true
	}
	f, err := root.Open(relPath)
	if err != nil {
		return false, true
	}
	defer func() { _ = f.Close() }()

	digest, err := hashReader(f)
	if err != nil || digest != expectedSHA {
		return false, true
	}
	return true, true
}
