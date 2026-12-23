package scratchexport

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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

// verifyStagedRegularFile returns the identity of the file that was staged.
func verifyStagedRegularFile(scratchRoot, stagedRel string, expectedBytes int64) (string, error) {
	root, err := fseffect.OpenReadRoot(scratchRoot)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()

	st, err := root.Stat(stagedRel, false, nil)
	if err != nil {
		return "", err
	}
	if !st.Mode.IsRegular() || (st.POSIX && st.Links != 1) || st.Size != expectedBytes {
		return "", fmt.Errorf("%w: staged file verification failed", ErrProvenanceMismatch)
	}
	return fspath.EntryIdentity(filepath.Join(scratchRoot, filepath.FromSlash(stagedRel)))
}

func verifyPublishedRegularFile(scratchRoot, destRel string, expectedBytes int64, expectedIdentity, expectedSHA string) (FileVersion, error) {
	root, err := fseffect.OpenReadRoot(scratchRoot)
	if err != nil {
		return FileVersion{}, err
	}
	defer func() { _ = root.Close() }()

	st, err := root.Stat(destRel, false, nil)
	if errors.Is(err, fs.ErrNotExist) {
		return FileVersion{}, fmt.Errorf("%w: published file is gone", ErrProvenanceMismatch)
	}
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
		if err != nil {
			return FileVersion{}, err
		}
		if digest != expectedSHA {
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

// removeStagedFile deletes the staged file of intent, and nothing else that may
// be at its path: the bytes must be the export's, and so must the file itself
// once its identity is known. A path with nothing there is already clean.
func removeStagedFile(scratchRoot string, intent PublicationIntent) error {
	rel := filepath.FromSlash(intent.stagedRel())
	if _, err := os.Lstat(filepath.Join(scratchRoot, rel)); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	err := fseffect.Remove(fseffect.RemoveRequest{
		Location: fseffect.Location{Root: scratchRoot, Rel: rel},
		BeforeCommit: func(target fseffect.Target) error {
			info, err := target.Lstat()
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() || info.Size() != intent.Bytes {
				return ErrProvenanceMismatch
			}
			f, err := target.Open()
			if err != nil {
				return err
			}
			defer func() { _ = f.Close() }()
			if intent.StagedIdentity != "" {
				actual, err := fspath.FileIdentity(f)
				if err != nil {
					return err
				}
				if !fspath.SameEntryAcrossRestart(intent.StagedIdentity, actual) {
					return ErrProvenanceMismatch
				}
			}
			digest, err := hashReader(f)
			if err != nil {
				return err
			}
			if digest != intent.SHA256 {
				return ErrProvenanceMismatch
			}
			return nil
		},
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
