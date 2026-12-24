package command

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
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
	if len(normPaths) == 0 {
		return nil, nil
	}
	stored, err := r.storedCustody(ctx)
	if err != nil {
		return nil, err
	}
	var urls []string
	for _, p := range normPaths {
		saved, err := r.exportSources(p)
		if err != nil {
			return nil, err
		}
		urls = appendUniqueProvenanceStrings(urls, append(r.custodyOf(p, stored), saved...)...)
	}
	return urls, nil
}

// exportSources is the origin on record with a saved result in scratch.
func (r *programRun) exportSources(path string) ([]string, error) {
	rel, scratchFile := r.scratchRelPath(path)
	if !scratchFile || r.fileReplaced(path) {
		return nil, nil
	}
	assessment, checked, err := r.inspectScratchCustody(rel)
	if err != nil || !checked {
		return nil, err
	}
	return assessment.ExternalSources(), nil
}

func (r *programRun) fileReplaced(path string) bool {
	r.provenance.mu.Lock()
	defer r.provenance.mu.Unlock()
	return r.provenance.clearedFiles[path]
}

// storedCustody reads what the session and its chat had recorded about files.
func (r *programRun) storedCustody(ctx context.Context) (evidence.CustodyLookup, error) {
	return r.storedCustodyFrom(ctx, r.custody)
}

func (r *programRun) storedCustodyFrom(ctx context.Context, store programCustodyReader) (evidence.CustodyLookup, error) {
	var lookups []evidence.CustodyLookup
	for _, id := range slices.Compact([]string{r.tc.Identity.SessionID, r.tc.ChatSessionID()}) {
		if id == "" || store == nil {
			continue
		}
		lookup, err := store.ExternalCustody(ctx, id, r.projectDir())
		if err != nil {
			return nil, err
		}
		lookups = append(lookups, lookup)
	}
	return func(path string) []string {
		var urls []string
		for _, lookup := range lookups {
			urls = appendUniqueProvenanceStrings(urls, lookup(path)...)
		}
		return urls
	}, nil
}

// custodyOf adds what this program did to a file to what was stored about it.
func (r *programRun) custodyOf(path string, stored evidence.CustodyLookup) []string {
	if path == "" {
		return nil
	}
	r.provenance.mu.Lock()
	own := slices.Clone(r.provenance.custodyFiles[path])
	cleared := r.provenance.clearedFiles[path]
	if len(own) == 0 && !cleared {
		own = slices.Clone(r.treeCustodyLocked(path))
	}
	r.provenance.mu.Unlock()
	if cleared {
		return own
	}
	return appendUniqueProvenanceStrings(own, stored(path)...)
}

// transferObserver follows the origin of files through the transfers of one
// command. The stored record is read once.
func (r *programRun) transferObserver(ctx context.Context) func(evidence.FileTransfer) (func(done ...evidence.FileTransfer), error) {
	var stored evidence.CustodyLookup
	return func(transfer evidence.FileTransfer) (func(done ...evidence.FileTransfer), error) {
		if stored == nil {
			lookup, err := r.storedCustody(ctx)
			if err != nil {
				return nil, err
			}
			stored = lookup
		}
		return r.beginFileTransfer(transfer, stored)
	}
}

func (r *programRun) beginFileTransfer(transfer evidence.FileTransfer, stored evidence.CustodyLookup) (func(done ...evidence.FileTransfer), error) {
	files, folder, err := transferredFiles(transfer.From)
	if err != nil {
		return nil, err
	}
	custody := func(path string) []string { return r.custodyOf(r.normalizeProvenancePath("", path), stored) }
	origins := make(map[string][]string, len(files))
	for _, file := range files {
		saved, err := r.exportSources(r.normalizeProvenancePath("", file.path))
		if err != nil {
			return nil, err
		}
		origins[file.path] = appendUniqueProvenanceStrings(custody(file.path), saved...)
		if file.target != "" {
			origins[file.path] = appendUniqueProvenanceStrings(origins[file.path], custody(file.target)...)
		}
	}
	// A folder that came from outside as a whole stays one entry.
	var whole []string
	fresh := false
	if folder {
		_, err := os.Lstat(transfer.To)
		whole, fresh = custody(transfer.From), errors.Is(err, fs.ErrNotExist)
	}
	recordExport, err := r.beginExportTransfer(r.normalizeProvenancePath("", transfer.From), r.normalizeProvenancePath("", transfer.To))
	if err != nil {
		return nil, err
	}
	return func(done ...evidence.FileTransfer) {
		if len(done) > 0 {
			_, err := os.Lstat(transfer.From)
			recordExport(errors.Is(err, fs.ErrNotExist))
		}
		if fresh && transfer.To != "" && len(whole) > 0 && len(done) > 0 {
			r.addCustodyTree(r.normalizeProvenancePath("", transfer.To), whole)
		}
		for file, urls := range origins {
			if len(urls) == 0 || slices.Equal(urls, whole) {
				continue
			}
			if _, err := os.Lstat(file); errors.Is(err, fs.ErrNotExist) {
				r.clearCustodyFile(r.normalizeProvenancePath("", file))
			}
		}
		give := func(file, to string) {
			if urls := origins[file]; !slices.Equal(custody(to), urls) {
				r.replaceCustodyFile(r.normalizeProvenancePath("", to), urls)
			}
		}
		for _, made := range done {
			if _, file := origins[made.From]; file {
				give(made.From, made.To)
				continue
			}
			for _, file := range files {
				if rest, inside := strings.CutPrefix(file.path, made.From+string(filepath.Separator)); inside {
					give(file.path, filepath.Join(made.To, rest))
				}
			}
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

// transferredFile is a file at the source. A link's target gives a copy its content.
type transferredFile struct{ path, target string }

// transferredFiles lists the files at source: itself, or all that a folder holds.
func transferredFiles(source string) (files []transferredFile, folder bool, err error) {
	err = filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		switch {
		case path == source && errors.Is(err, fs.ErrNotExist):
			return nil // The operation reports a missing source in its own words.
		case err != nil:
			return err
		case entry.IsDir():
			folder = true
			return nil
		}
		file := transferredFile{path: path}
		if entry.Type()&fs.ModeSymlink != 0 {
			file.target, _ = filepath.EvalSymlinks(path) // A dangling link has no content.
		}
		files = append(files, file)
		return nil
	})
	return files, folder, err
}
