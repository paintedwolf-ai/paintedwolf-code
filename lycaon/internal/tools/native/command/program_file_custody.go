package command

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/evidence"
)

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
	return func(sourceGone bool) {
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
