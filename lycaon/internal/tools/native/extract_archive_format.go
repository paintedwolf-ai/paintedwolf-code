package native

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

type extractEntryResult struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
}

// ExtractResult is the extraction receipt: the committed entries, and the
// existing destination files an extraction without overwrite left in place.
type ExtractResult struct {
	Path      string               `json:"path"`
	Dest      string               `json:"dest"`
	Extracted []extractEntryResult `json:"extracted"`
	Entries   int                  `json:"entries"`
	Bytes     int64                `json:"bytes"`
	Skipped   []string             `json:"skipped,omitempty"`
}

// extractMadeEntry records one file or folder committed during extraction.
// auxiliary marks directories created on the way (destination or parent
// folders) that represent a filesystem effect without counting as unpacked
// archive entries.
type extractMadeEntry struct {
	rel       string
	abs       string
	bytes     int64
	folder    bool
	auxiliary bool
}

// extractBudget meters one extraction. Its ceilings are the catalog's
// archive_extract_entries and archive_extract_bytes, the latter further bound
// by archive_expansion_ratio times the archive's compressed size.
type extractBudget struct {
	entries    int
	bytes      int64
	made       []extractMadeEntry
	skipped    []string
	maxEntries int
	maxBytes   int64
}

// archiveLimit reads one archive ceiling from the frozen catalog.
func archiveLimit(id string) int64 {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	if err != nil {
		return 0
	}
	for _, limit := range catalog.Language.Limits {
		if limit.ID == id {
			return limit.Maximum
		}
	}
	return 0
}

func newExtractBudget(archiveBytes int64) (*extractBudget, error) {
	entries, bytes, ratio := archiveLimit("archive_extract_entries"), archiveLimit("archive_extract_bytes"), archiveLimit("archive_expansion_ratio")
	if entries < 1 || bytes < 1 || ratio < 1 {
		return nil, fmt.Errorf("compiled language is missing archive extraction ceilings")
	}
	if archiveBytes > 0 && archiveBytes <= bytes/ratio {
		bytes = archiveBytes * ratio
	}
	return &extractBudget{made: make([]extractMadeEntry, 0, 16), maxEntries: int(entries), maxBytes: bytes}, nil
}

func (b *extractBudget) entryLimit() int {
	if b.maxEntries == 0 {
		b.maxEntries = int(archiveLimit("archive_extract_entries"))
	}
	return b.maxEntries
}

func (b *extractBudget) byteLimit() int64 {
	if b.maxBytes == 0 {
		b.maxBytes = archiveLimit("archive_extract_bytes")
	}
	return b.maxBytes
}

func (b *extractBudget) checkEntry() error {
	if b.entries >= b.entryLimit() {
		return &toolrejection.ToolReject{Code: policycode.ExtractEntryLimit, Data: map[string]any{
			"max_entries": b.entryLimit(), "entries": b.entries,
		}}
	}
	return nil
}

func (b *extractBudget) addMade(rel, abs string, n int64, folder bool) {
	b.entries++
	b.bytes += n
	b.made = append(b.made, extractMadeEntry{rel: rel, abs: abs, bytes: n, folder: folder})
}

// countEntry reads one entry for its size alone.
func (b *extractBudget) countEntry(open func() (io.ReadCloser, error)) error {
	rc, err := open()
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()
	remaining := b.byteLimit() - b.bytes
	n, err := io.Copy(io.Discard, io.LimitReader(rc, remaining+1))
	b.bytes += n
	b.entries++
	if err == nil && n > remaining {
		err = &toolrejection.ToolReject{Code: policycode.ExtractSizeExceeded, Data: map[string]any{"max_uncompressed_bytes": b.byteLimit(), "bytes": b.bytes}}
	}
	return err
}

func (b *extractBudget) addAuxiliaryDir(rel, abs string) {
	b.made = append(b.made, extractMadeEntry{rel: rel, abs: abs, folder: true, auxiliary: true})
}

func (b *extractBudget) hasEffect() bool {
	return len(b.made) > 0
}

func (b *extractBudget) extractedResults() []extractEntryResult {
	out := make([]extractEntryResult, 0, len(b.made))
	for _, entry := range b.made {
		if entry.auxiliary {
			continue
		}
		out = append(out, extractEntryResult{Path: entry.rel, Bytes: entry.bytes})
	}
	return out
}

func (b *extractBudget) originChanges(archiveAbs string) []evidence.FileChange {
	changes := make([]evidence.FileChange, 0, len(b.made))
	from := []string{archiveAbs}
	for _, entry := range b.made {
		if entry.folder || entry.auxiliary || entry.abs == "" {
			continue
		}
		changes = append(changes, evidence.FileChange{
			Kind: evidence.FileWritten,
			Path: entry.abs,
			From: from,
		})
	}
	return changes
}

type archiveFormatEntry struct {
	format   string
	suffixes []string
	extract  func(extractSink, fseffect.Location, *extractBudget, entryGuard) error
}

var archiveFormatTable = []archiveFormatEntry{
	{format: "zip", suffixes: []string{".zip"}, extract: extractZipFile},
	{format: "tar", suffixes: []string{".tar"}, extract: extractTarFormat("tar")},
	{format: "tar.gz", suffixes: []string{".tar.gz", ".tgz"}, extract: extractTarFormat("tar.gz")},
	{format: "tar.bz2", suffixes: []string{".tar.bz2", ".tbz2"}, extract: extractTarFormat("tar.bz2")},
	{format: "tar.xz", suffixes: []string{".tar.xz", ".txz"}, extract: extractTarFormat("tar.xz")},
	{format: "tar.zst", suffixes: []string{".tar.zst", ".tzst"}, extract: extractTarFormat("tar.zst")},
}

func extractTarFormat(format string) func(extractSink, fseffect.Location, *extractBudget, entryGuard) error {
	return func(sink extractSink, archive fseffect.Location, budget *extractBudget, guard entryGuard) error {
		return extractTarFile(sink, archive, format, budget, guard)
	}
}

func allowedArchiveSuffixes() []string {
	out := make([]string, 0, 10)
	for _, entry := range archiveFormatTable {
		out = append(out, entry.suffixes...)
	}
	return out
}

func allowedArchiveFormats() []string {
	out := make([]string, 0, len(archiveFormatTable))
	for _, entry := range archiveFormatTable {
		out = append(out, entry.format)
	}
	return out
}

func offendingArchiveSuffix(cleanPath string) string {
	base := path.Base(cleanPath)
	ext := path.Ext(base)
	if ext == "" || ext == base {
		return base
	}
	stem := strings.TrimSuffix(base, ext)
	if strings.HasSuffix(strings.ToLower(stem), ".tar") {
		return stem[len(stem)-len(".tar"):] + ext
	}
	return ext
}

func resolveArchiveFormat(archivePath, explicitFormat string) (archiveFormatEntry, error) {
	cleanPath := filepath.ToSlash(archivePath)
	if explicitFormat != "" {
		for _, entry := range archiveFormatTable {
			if entry.format == explicitFormat {
				return entry, nil
			}
		}
		return archiveFormatEntry{}, &toolrejection.ToolReject{
			Code: policycode.ExtractFormatUnsupported,
			Data: map[string]any{
				"path":                   cleanPath,
				"format":                 explicitFormat,
				"extract_format_cause":   "invalid_format",
				"extract_invalid_format": true,
				"extract_rejected_value": explicitFormat,
				"extract_allowed":        allowedArchiveFormats(),
			},
		}
	}
	lower := strings.ToLower(cleanPath)
	var matched archiveFormatEntry
	bestLen := 0
	for _, entry := range archiveFormatTable {
		for _, suffix := range entry.suffixes {
			if len(suffix) > bestLen && strings.HasSuffix(lower, suffix) {
				matched = entry
				bestLen = len(suffix)
			}
		}
	}
	if bestLen > 0 {
		return matched, nil
	}
	offending := offendingArchiveSuffix(cleanPath)
	return archiveFormatEntry{}, &toolrejection.ToolReject{
		Code: policycode.ExtractFormatUnsupported,
		Data: map[string]any{
			"path":                   cleanPath,
			"extension":              offending,
			"extract_format_cause":   "unsupported_suffix",
			"extract_invalid_format": false,
			"extract_rejected_value": offending,
			"extract_allowed":        allowedArchiveSuffixes(),
		},
	}
}

func safeArchiveEntryName(name string) (string, error) {
	name = strings.TrimSpace(name)
	name = strings.ReplaceAll(name, "\\", "/")
	if name == "" {
		return "", extractZipSlip(name)
	}
	if strings.HasPrefix(name, "/") || strings.HasPrefix(name, "../") || strings.Contains(name, "/../") {
		return "", extractZipSlip(name)
	}
	parts := strings.Split(name, "/")
	clean := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" || p == "." {
			continue
		}
		if p == ".." {
			return "", extractZipSlip(name)
		}
		clean = append(clean, p)
	}
	if len(clean) == 0 {
		return "", extractZipSlip(name)
	}
	return strings.Join(clean, "/"), nil
}

func extractZipSlip(name string) error {
	return &toolrejection.ToolReject{
		Code: policycode.ExtractZipSlip,
		Data: map[string]any{"entry": name},
	}
}

// entryGuard validates each archive destination before extraction.
type entryGuard func(relEntry, absTarget string) error

const (
	unpackAnnounceBatchSize      = 64
	unpackAnnounceMaxBufferBytes = 1 << 20
)

func extractZipFile(sink extractSink, archive fseffect.Location, budget *extractBudget, guard entryGuard) error {
	f, err := projectpaths.OpenForHost(archive.Root, archive.Rel)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	zr, err := zip.NewReader(f, info.Size())
	if err != nil {
		return fmt.Errorf("open zip: %w", err)
	}
	for start := 0; start < len(zr.File); {
		end := min(start+unpackAnnounceBatchSize, len(zr.File))
		var announcePaths []string
		for _, zf := range zr.File[start:end] {
			mode := zf.FileInfo().Mode()
			isDir := mode.IsDir() || strings.HasSuffix(zf.Name, "/")
			isLink := mode&os.ModeSymlink != 0
			if isDir || isLink {
				continue
			}
			if _, target, skip, err := sink.resolveEntryTarget(zf.Name, false, false); err == nil && !skip {
				if !sink.overwrite {
					if _, lerr := os.Lstat(target.Abs); lerr == nil {
						continue
					}
				}
				announcePaths = append(announcePaths, target.Abs)
			}
		}
		if err := sink.announce(announcePaths); err != nil {
			return err
		}
		for _, zf := range zr.File[start:end] {
			mode := zf.FileInfo().Mode()
			err := sink.entry(zf.Name, mode.IsDir() || strings.HasSuffix(zf.Name, "/"), mode&os.ModeSymlink != 0, budget, guard, func() (io.ReadCloser, error) { return zf.Open() })
			if err != nil {
				return err
			}
		}
		start = end
	}
	return nil
}

type bufferedTarFile struct {
	name   string
	target string
	body   []byte
}

// extractTarFile extracts a plain, gzip, bzip2, xz or zstd tar stream.
func extractTarFile(sink extractSink, archive fseffect.Location, format string, budget *extractBudget, guard entryGuard) error {
	f, err := projectpaths.OpenForHost(archive.Root, archive.Rel)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	stream, closeStream, err := OpenArchiveStream(format, f, info.Size())
	if err != nil {
		return err
	}
	defer closeStream()
	tr := tar.NewReader(stream)

	var pending []bufferedTarFile
	var pendingBytes int64
	flushPending := func() error {
		if len(pending) == 0 {
			return nil
		}
		paths := make([]string, 0, len(pending))
		for _, item := range pending {
			if !sink.overwrite {
				if _, lerr := os.Lstat(item.target); lerr == nil {
					continue
				}
			}
			paths = append(paths, item.target)
		}
		if err := sink.announce(paths); err != nil {
			return err
		}
		for _, item := range pending {
			body := item.body
			if err := sink.entry(item.name, false, false, budget, guard, func() (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(body)), nil
			}); err != nil {
				return err
			}
		}
		pending = pending[:0]
		pendingBytes = 0
		return nil
	}

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar: %w", err)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := flushPending(); err != nil {
				return err
			}
			if err := sink.entry(hdr.Name, true, false, budget, guard, nil); err != nil {
				return err
			}
		case tar.TypeSymlink, tar.TypeLink:
			if err := flushPending(); err != nil {
				return err
			}
			if err := sink.entry(hdr.Name, false, true, budget, guard, nil); err != nil {
				return err
			}
		case tar.TypeReg:
			_, target, skip, resErr := sink.resolveEntryTarget(hdr.Name, false, false)
			if resErr != nil || skip || hdr.Size < 0 || hdr.Size > unpackAnnounceMaxBufferBytes {
				if err := flushPending(); err != nil {
					return err
				}
				if resErr == nil && !skip {
					alreadyExists := false
					if !sink.overwrite {
						if _, lerr := os.Lstat(target.Abs); lerr == nil {
							alreadyExists = true
						}
					}
					if !alreadyExists {
						if err := sink.announce([]string{target.Abs}); err != nil {
							return err
						}
					}
				}
				if err := sink.entry(hdr.Name, false, false, budget, guard, func() (io.ReadCloser, error) { return io.NopCloser(tr), nil }); err != nil {
					return err
				}
				continue
			}
			if len(pending) >= unpackAnnounceBatchSize || pendingBytes+hdr.Size > unpackAnnounceMaxBufferBytes {
				if err := flushPending(); err != nil {
					return err
				}
			}
			body, err := io.ReadAll(io.LimitReader(tr, hdr.Size+1))
			if err != nil {
				return fmt.Errorf("read tar entry %s: %w", hdr.Name, err)
			}
			pending = append(pending, bufferedTarFile{name: hdr.Name, target: target.Abs, body: body})
			pendingBytes += int64(len(body))
		default:
			continue
		}
	}
	return flushPending()
}

// extractSink is one extraction's destination and entry selection.
type extractSink struct {
	ctx        context.Context
	tctx       tools.ToolContext
	dest       mutationTarget
	archiveAbs string
	strip      int
	overwrite  bool
	// checked covers the files that an extraction with overwrite replaces.
	checked  sourceview.Checked
	selected func(string) bool
	flatten  bool
	folder   *extractFolder
	survey   *extractSurvey
}

// extractFolder is the destination folder. A missing one is made for the first
// entry that is written, so an archive that cannot be read leaves none.
type extractFolder struct {
	missing bool
	make    func() error
}

func (f *extractFolder) ensure() error {
	if !f.missing {
		return nil
	}
	f.missing = false
	return f.make()
}

// extractSurvey collects what an extraction will write, and writes nothing.
type extractSurvey struct {
	seen    map[string]bool
	changes []RuledChange
}

// add takes a place once. found says that the archive gave its name.
func (v *extractSurvey) add(target mutationTarget, found bool) {
	if !v.seen[target.Abs] {
		v.seen[target.Abs] = true
		v.changes = append(v.changes, RuledChange{Op: api.SourceChangeOpWrite, From: projectpaths.Resolved{Abs: target.Abs}, Found: found})
	}
}

// addFolders adds the folders that are made for rel.
func (v *extractSurvey) addFolders(s extractSink, rel string) {
	for ; rel != "." && rel != "/"; rel = path.Dir(rel) {
		target := s.target(rel)
		if _, err := os.Lstat(target.Abs); err == nil {
			return
		}
		v.add(target, true)
	}
}

// announce says which files the extraction is about to write.
func (s extractSink) announce(paths []string) error {
	if s.survey != nil || len(paths) == 0 {
		return nil
	}
	return evidence.AnnounceUnpackFiles(s.ctx, s.archiveAbs, paths)
}

func (s extractSink) target(rel string) mutationTarget {
	rel = filepath.FromSlash(rel)
	return mutationTarget{
		Abs:      filepath.Join(s.dest.Abs, rel),
		Location: fseffect.Location{Root: s.dest.Location.Root, Rel: filepath.Join(s.dest.Location.Rel, rel)},
	}
}

func (s extractSink) resolveEntryTarget(name string, isDir, isLink bool) (string, mutationTarget, bool, error) {
	if isDir && path.Clean(strings.ReplaceAll(name, "\\", "/")) == "." {
		return "", mutationTarget{}, true, nil
	}
	rel, err := safeArchiveEntryName(name)
	if err != nil {
		return "", mutationTarget{}, false, err
	}
	if s.selected != nil && !s.selected(rel) {
		return "", mutationTarget{}, true, nil
	}
	if s.strip > 0 {
		parts := strings.Split(rel, "/")
		if len(parts) <= s.strip {
			return "", mutationTarget{}, true, nil
		}
		rel = strings.Join(parts[s.strip:], "/")
	}
	if s.flatten {
		if isDir {
			return "", mutationTarget{}, true, nil
		}
		rel = path.Base(rel)
	}
	target := s.target(rel)
	// Nothing in a folder that is still to be made can lead out of it.
	if !s.folder.missing && !pathWithinDir(s.dest.Abs, target.Abs) {
		return "", mutationTarget{}, false, extractZipSlip(name)
	}
	if isLink {
		return "", mutationTarget{}, false, &toolrejection.ToolReject{Code: policycode.ExtractZipSlip, Data: map[string]any{"entry": name, "reason": "archive links are not extracted"}}
	}
	return rel, target, false, nil
}

// entry admits and writes one archive entry. Names are confined before
// selection and stripping, links are refused rather than created, and every
// write passes the entry and byte budgets and the governed-path guard first.
// Flattening writes each file under its base name and skips directories. A
// directory entry naming the archive root (./) is the destination itself.
func (s extractSink) entry(name string, isDir, isLink bool, budget *extractBudget, guard entryGuard, open func() (io.ReadCloser, error)) error {
	rel, target, skip, err := s.resolveEntryTarget(name, isDir, isLink)
	if err != nil || skip {
		return err
	}
	if err := budget.checkEntry(); err != nil {
		return err
	}
	if err := guard(rel, target.Abs); err != nil {
		return err
	}
	if isDir {
		if s.survey != nil {
			s.survey.addFolders(s, rel)
			budget.entries++
			return nil
		}
		if err := s.folder.ensure(); err != nil {
			return err
		}
		if _, err := mkdirAgentPath(s.ctx, s.tctx, target, nil); err != nil {
			var appliedErr *sourceeffect.AppliedError
			if errors.As(err, &appliedErr) {
				budget.addMade(rel, target.Abs, 0, true)
			}
			return fmt.Errorf("mkdir %s: %w", rel, err)
		}
		budget.addMade(rel, target.Abs, 0, true)
		return nil
	}
	if !s.overwrite {
		if _, err := os.Lstat(target.Abs); err == nil {
			budget.skipped = append(budget.skipped, rel)
			return nil
		}
	}
	parentRel := filepath.ToSlash(filepath.Dir(filepath.FromSlash(rel)))
	if s.survey != nil {
		s.survey.addFolders(s, parentRel)
		s.survey.add(target, true)
		return budget.countEntry(open)
	}
	if err := s.folder.ensure(); err != nil {
		return err
	}
	parentTarget := s.target(parentRel)
	createdParents, err := mkdirAgentPath(s.ctx, s.tctx, parentTarget, nil)
	if createdParents > 0 {
		budget.addAuxiliaryDir(parentRel, parentTarget.Abs)
	}
	if err != nil {
		var appliedErr *sourceeffect.AppliedError
		if createdParents == 0 && errors.As(err, &appliedErr) {
			budget.addAuxiliaryDir(parentRel, parentTarget.Abs)
		}
		return fmt.Errorf("mkdir parent %s: %w", rel, err)
	}
	rc, err := open()
	if err != nil {
		return fmt.Errorf("open archive entry %s: %w", rel, err)
	}
	_, err = writeExtractFile(s, rel, target, rc, budget)
	_ = rc.Close()
	if err != nil {
		if !s.overwrite && (errors.Is(err, os.ErrExist) || errors.Is(err, errMutationSnapshotMoved)) {
			budget.skipped = append(budget.skipped, rel)
			return nil
		}
		return err
	}
	return nil
}

func writeExtractFile(sink extractSink, rel string, target mutationTarget, r io.Reader, budget *extractBudget) (int64, error) {
	remaining := budget.byteLimit() - budget.bytes
	checked := sourceview.NewEntry(target.Abs)
	if sink.overwrite {
		checked = sink.checked.At(target.Abs)
	}
	result, err := applyAgentStream(sink.ctx, sink.tctx, checked, agentStreamRequest{
		Target: target, Source: io.LimitReader(r, remaining+1),
		BeforeCommit: func(_ fseffect.Target, staged fseffect.Result) error {
			if staged.Bytes <= remaining {
				return nil
			}
			return &toolrejection.ToolReject{
				Code: policycode.ExtractSizeExceeded,
				Data: map[string]any{
					"max_uncompressed_bytes": budget.byteLimit(),
					"bytes":                  budget.bytes + staged.Bytes,
				},
			}
		},
	})
	if result.Publication.Committed() {
		budget.addMade(rel, target.Abs, result.Bytes, false)
		checked.Report(sink.ctx, sink.tctx)
	}
	if err != nil {
		return 0, err
	}
	return result.Bytes, nil
}

// pathWithinDir rejects existing symlink escapes from base.
func pathWithinDir(base, target string) bool {
	baseAbs, targetAbs := fspath.CanonicalPath(base), fspath.CanonicalPath(target)
	if baseAbs == "" || targetAbs == "" {
		return false
	}
	// Canonical resolution falls back to the deepest reachable ancestor rather
	// than failing, so an unstattable base would be compared as a plain string.
	// A missing target is ordinary — it is what is about to be created.
	if info, err := os.Stat(baseAbs); err != nil || !info.IsDir() {
		return false
	}
	rel, err := filepath.Rel(baseAbs, targetAbs)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}
