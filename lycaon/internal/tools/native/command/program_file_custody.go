package command

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/scratchexport"
)

func (r *programRun) scratchRelPath(normPath string) (string, bool) {
	if r == nil {
		return "", false
	}
	trimmed := strings.TrimSpace(normPath)
	if trimmed == "" {
		return "", false
	}
	for _, prefix := range []string{"@scratch/", "$scratch/"} {
		if strings.HasPrefix(trimmed, prefix) {
			dest, err := scratch.NormalizeDestination(strings.TrimPrefix(trimmed, prefix))
			if err != nil {
				return "", false
			}
			return dest.RelPath, true
		}
	}
	scratchDir := strings.TrimSpace(r.tc.Host.SessionScratchDir)
	if scratchDir == "" {
		return "", false
	}
	cleanScratch := filepath.Clean(fspath.CanonicalPath(scratchDir))
	cleanPath := filepath.Clean(fspath.CanonicalPath(trimmed))
	rel, err := filepath.Rel(cleanScratch, cleanPath)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	dest, err := scratch.NormalizeDestination(filepath.ToSlash(rel))
	if err != nil {
		return "", false
	}
	return dest.RelPath, true
}

func (r *programRun) inspectScratchCustody(rel string) (scratchexport.CustodyAssessment, bool, error) {
	if r == nil || r.tc.Host.ScratchExport == nil {
		return scratchexport.CustodyAssessment{}, false, nil
	}
	scratchDir := strings.TrimSpace(r.tc.Host.SessionScratchDir)
	metaDir := strings.TrimSpace(r.tc.Host.SessionScratchExportMetaDir)
	sessionID := strings.TrimSpace(r.tc.Identity.SessionID)
	if scratchDir == "" || metaDir == "" || sessionID == "" {
		return scratchexport.CustodyAssessment{}, false, nil
	}
	assessment, err := r.tc.Host.ScratchExport.Inspect(metaDir, scratchDir, sessionID, rel)
	if err != nil {
		return scratchexport.CustodyAssessment{}, false, err
	}
	return assessment, true, nil
}

func (r *programRun) lookupCustodyURLs(ctx context.Context, normPaths []string) ([]string, error) {
	var urls []string
	var storeQueryPaths []string
	r.provenance.mu.Lock()
	for _, p := range normPaths {
		if p == "" {
			continue
		}
		if inProg, ok := r.provenance.custodyFiles[p]; ok && len(inProg) > 0 {
			urls = appendUniqueProvenanceStrings(urls, inProg...)
		} else if !r.provenance.clearedFiles[p] {
			urls = appendUniqueProvenanceStrings(urls, r.treeCustodyLocked(p)...)
		}
		if r.provenance.clearedFiles == nil || !r.provenance.clearedFiles[p] {
			storeQueryPaths = appendUniqueProvenanceStrings(storeQueryPaths, p)
		}
	}
	r.provenance.mu.Unlock()

	for _, p := range storeQueryPaths {
		rel, ok := r.scratchRelPath(p)
		if !ok {
			continue
		}
		assessment, checked, err := r.inspectScratchCustody(rel)
		if err != nil {
			return nil, err
		}
		if checked {
			urls = appendUniqueProvenanceStrings(urls, assessment.ExternalSources()...)
		}
	}

	store := r.custody
	if store == nil || len(storeQueryPaths) == 0 {
		return urls, nil
	}
	projDir := r.projectDir()
	sessionIDs := []string{r.tc.Identity.SessionID}
	if chatID := r.tc.ChatSessionID(); chatID != "" && chatID != r.tc.Identity.SessionID {
		sessionIDs = append(sessionIDs, chatID)
	}
	for _, sid := range sessionIDs {
		if sid == "" {
			continue
		}
		found, err := store.ExternalCustodyURLsForPaths(ctx, sid, projDir, storeQueryPaths)
		if err != nil {
			return nil, err
		}
		urls = appendUniqueProvenanceStrings(urls, found...)
	}
	return urls, nil
}

// beginFileTransfer reads where the source came from. The returned function
// gives that origin to the destination and takes it from a source that is gone.
func (r *programRun) beginFileTransfer(ctx context.Context, transfer evidence.FileTransfer) (func(sourceGone bool), error) {
	source, destination := r.normalizeProvenancePath("", transfer.From), r.normalizeProvenancePath("", transfer.To)
	var urls []string
	folder := false
	if destination != "" {
		files, isFolder, err := transferredFiles(transfer.From)
		if err != nil {
			return nil, err
		}
		folder = isFolder
		names := make([]string, len(files))
		for i, file := range files {
			names[i] = r.normalizeProvenancePath("", file)
		}
		if urls, err = r.lookupCustodyURLs(ctx, names); err != nil {
			return nil, err
		}
	}
	recordExport, err := r.beginExportTransfer(source, destination)
	if err != nil {
		return nil, err
	}
	return func(sourceGone bool) {
		recordExport(sourceGone)
		if sourceGone && source != destination {
			r.clearCustodyFile(source)
		}
		switch {
		case destination == "":
		case folder:
			r.addCustodyTree(destination, urls)
		case len(urls) > 0:
			r.addCustodyFile(destination, urls)
		default:
			r.clearCustodyFile(destination)
		}
	}, nil
}

// beginExportTransfer does the same for the record of a saved result whose copy
// stays in scratch.
func (r *programRun) beginExportTransfer(source, destination string) (func(sourceGone bool), error) {
	none := func(bool) {}
	from, saved := r.scratchRelPath(source)
	to, stays := r.scratchRelPath(destination)
	if !saved || !stays {
		return none, nil
	}
	assessment, checked, err := r.inspectScratchCustody(from)
	if err != nil || !checked || !assessment.Found {
		return none, err
	}
	return func(sourceGone bool) {
		exact := !sourceGone && !assessment.Mutated && !assessment.PendingIntent
		host := r.tc.Host
		if _, err := host.ScratchExport.RecordDerivedCopy(strings.TrimSpace(host.SessionScratchExportMetaDir), strings.TrimSpace(host.SessionScratchDir), assessment.Record, to, exact); err != nil {
			r.recordCustodyError(err)
		}
	}, nil
}

// transferredFiles lists the source itself and, for a folder, all that is in it.
func transferredFiles(source string) (files []string, folder bool, err error) {
	err = filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if path == source && errors.Is(err, fs.ErrNotExist) {
			return nil // The operation reports a missing source in its own words.
		}
		if err != nil {
			return err
		}
		folder = folder || entry.IsDir()
		files = append(files, path)
		return nil
	})
	return files, folder, err
}
