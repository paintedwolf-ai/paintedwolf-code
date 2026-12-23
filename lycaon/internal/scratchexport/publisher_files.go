package scratchexport

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/scratch"
)

func buildReceipt(intent PublicationIntent, version FileVersion) Receipt {
	return Receipt{
		SavedPath:         intent.DisplayPath,
		RelPath:           intent.DestRel,
		Format:            intent.Format,
		Bytes:             intent.Bytes,
		SHA256:            intent.SHA256,
		Complete:          intent.Complete,
		Lines:             cloneInt64Ptr(intent.Lines),
		Rows:              cloneInt64Ptr(intent.Rows),
		OriginalTotal:     cloneInt64Ptr(intent.OriginalTotal),
		ProducerTruncated: intent.ProducerTruncated,
		ExportTruncated:   intent.ExportTruncated,
		Continuation:      intent.Continuation,
		FileVersion:       version,
	}
}

func writeIntent(hostMetaRoot, intentRel string, intent PublicationIntent) error {
	data, err := json.Marshal(intent)
	if err != nil {
		return fmt.Errorf("marshal publication intent: %w", err)
	}
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: hostMetaRoot, Rel: filepath.FromSlash(intentRel)},
		Source:   bytes.NewReader(data),
		Mode:     0o600,
		DirMode:  0o700,
	})
	return err
}

func verifyStagedRegularFile(scratchRoot, stagedRel string, expectedBytes int64) (string, *scratch.StatFingerprint, error) {
	root, err := fseffect.OpenReadRoot(scratchRoot)
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = root.Close() }()

	st, err := root.Stat(stagedRel, false, nil)
	if err != nil {
		return "", nil, err
	}
	if !st.Mode.IsRegular() || (st.POSIX && st.Links != 1) || st.Size != expectedBytes {
		return "", nil, fmt.Errorf("%w: staged file verification failed", ErrProvenanceMismatch)
	}
	f, err := root.Open(stagedRel)
	if err != nil {
		return "", nil, err
	}
	info, statErr := f.Stat()
	_ = f.Close()
	if statErr != nil {
		return "", nil, statErr
	}
	id, err := fspath.EntryIdentity(filepath.Join(scratchRoot, filepath.FromSlash(stagedRel)))
	if err != nil {
		return "", nil, err
	}
	var fpPtr *scratch.StatFingerprint
	if fp, ok := scratch.StatFingerprintFromInfo(info); ok {
		fpPtr = &fp
	}
	return id, fpPtr, nil
}

func verifyPublishedRegularFile(scratchRoot, destRel string, expectedBytes int64, expectedIdentity, expectedSHA string) (FileVersion, error) {
	root, err := fseffect.OpenReadRoot(scratchRoot)
	if err != nil {
		return FileVersion{}, err
	}
	defer func() { _ = root.Close() }()

	st, err := root.Stat(destRel, false, nil)
	if err != nil {
		return FileVersion{}, err
	}
	if !st.Mode.IsRegular() || (st.POSIX && st.Links != 1) || st.Size != expectedBytes {
		return FileVersion{}, fmt.Errorf("%w: published file verification failed", ErrProvenanceMismatch)
	}
	f, err := root.Open(destRel)
	if err != nil {
		return FileVersion{}, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return FileVersion{}, err
	}
	if info.Size() != expectedBytes {
		return FileVersion{}, fmt.Errorf("%w: published size %d differs from staged %d", ErrProvenanceMismatch, info.Size(), expectedBytes)
	}
	version, err := captureFileVersion(filepath.Join(scratchRoot, filepath.FromSlash(destRel)), info)
	if err != nil {
		return FileVersion{}, err
	}
	if expectedIdentity != "" && !fspath.SameEntryAcrossRestart(expectedIdentity, version.EntryIdentity) {
		return FileVersion{}, fmt.Errorf("%w: published entry identity differs from staged file", ErrProvenanceMismatch)
	}
	if expectedSHA != "" {
		digest, err := hashReader(f)
		if err != nil || digest != expectedSHA {
			return FileVersion{}, fmt.Errorf("%w: published digest differs from staged file", ErrProvenanceMismatch)
		}
	}
	return version, nil
}

func buildOriginRecord(intent PublicationIntent, version FileVersion) OriginRecord {
	origin := NormalizeOrigin(intent.Origin)
	return OriginRecord{
		SessionID:         intent.SessionID,
		InvocationID:      intent.InvocationID,
		RelPath:           intent.DestRel,
		DisplayPath:       intent.DisplayPath,
		Format:            intent.Format,
		SHA256:            intent.SHA256,
		Bytes:             intent.Bytes,
		FileVersion:       version,
		Custody:           origin.Custody,
		ExternalUntrusted: origin.ExternalUntrusted,
		SourceHandle:      origin.SourceHandle,
		SourceTool:        origin.SourceTool,
		SourceURLs:        origin.SourceURLs,
		ExactMappingValid: origin.ExactMappingValid,
		Ranges:            origin.Ranges,
		PublishedAt:       time.Now().UTC().Format(time.RFC3339Nano),
	}
}

func mapPublishError(scratchRoot string, dest scratch.Destination, err error) error {
	if errors.Is(err, fseffect.ErrSymlink) {
		return fmt.Errorf("%w: %s", ErrSymlinkComponent, dest.RelPath)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: %s", ErrParentMissing, dest.ParentRel)
	}
	if errors.Is(err, fs.ErrExist) {
		if _, preflightErr := PreflightDestination(scratchRoot, dest.RelPath); preflightErr != nil {
			return preflightErr
		}
		return fmt.Errorf("%w: %s", ErrDestinationExists, dest.RelPath)
	}
	return err
}

// removeStagedFile deletes ONLY the exact validated private staging path whose
// held descriptor identity (via fspath.FileIdentity), stat fingerprint, and
// SHA-256 all match the recorded staged file. It fails closed whenever
// expectedIdentity or expectedStat is absent, so a file is never deleted merely
// because its contents match (including same-byte different-inode replacements
// before or after identity binding).
func removeStagedFile(scratchRoot, stagedRel, expectedIdentity, expectedSHA string, expectedStat *scratch.StatFingerprint) error {
	if expectedIdentity == "" || expectedStat == nil {
		// If staging failed before any temp entry was created, nothing exists to clean up.
		if _, err := os.Lstat(filepath.Join(scratchRoot, filepath.FromSlash(stagedRel))); errors.Is(err, fs.ErrNotExist) {
			return fs.ErrNotExist
		}
		return fmt.Errorf("%w: missing bound staged identity or stat fingerprint", ErrProvenanceMismatch)
	}
	return fseffect.Remove(fseffect.RemoveRequest{
		Location: fseffect.Location{Root: scratchRoot, Rel: filepath.FromSlash(stagedRel)},
		BeforeCommit: func(target fseffect.Target) error {
			info, err := target.Lstat()
			if err != nil || !info.Mode().IsRegular() {
				return ErrProvenanceMismatch
			}
			liveFP, ok := scratch.StatFingerprintFromInfo(info)
			if !ok ||
				liveFP.Dev != expectedStat.Dev ||
				liveFP.Ino != expectedStat.Ino ||
				liveFP.Size != expectedStat.Size ||
				liveFP.Mode != expectedStat.Mode ||
				liveFP.MtimeSec != expectedStat.MtimeSec ||
				liveFP.MtimeNsec != expectedStat.MtimeNsec {
				return ErrProvenanceMismatch
			}
			f, err := target.Open()
			if err != nil {
				return ErrProvenanceMismatch
			}
			defer func() { _ = f.Close() }()
			actualID, idErr := fspath.FileIdentity(f)
			if idErr != nil || !fspath.SameEntryAcrossRestart(expectedIdentity, actualID) {
				return ErrProvenanceMismatch
			}
			if expectedSHA != "" {
				digest, hashErr := hashReader(f)
				if hashErr != nil || digest != expectedSHA {
					return ErrProvenanceMismatch
				}
			}
			return nil
		},
	})
}

func removeFile(root, rel string) error {
	err := fseffect.Remove(fseffect.RemoveRequest{
		Location: fseffect.Location{Root: root, Rel: filepath.FromSlash(rel)},
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func findIntentForOccurrence(hostMetaRoot, sessionID, invocationID string) (string, PublicationIntent, bool, error) {
	intentsDirAbs := filepath.Join(hostMetaRoot, intentsSubdir)
	entries, err := os.ReadDir(intentsDirAbs)
	if errors.Is(err, fs.ErrNotExist) {
		return "", PublicationIntent{}, false, nil
	}
	if err != nil {
		return "", PublicationIntent{}, false, err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		rel := intentsSubdir + "/" + entry.Name()
		intent, loadErr := loadIntent(hostMetaRoot, rel)
		if loadErr != nil {
			continue
		}
		if intent.SessionID == sessionID && intent.InvocationID == invocationID {
			return rel, intent, true, nil
		}
	}
	return "", PublicationIntent{}, false, nil
}
