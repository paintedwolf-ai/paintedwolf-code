package guidance

import (
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/textfile"
)

// maxTreeVerifyBytes caps the working-tree file a host citation check will read.
var maxTreeVerifyBytes int64 = 4 << 20 // 4 MiB

// beforeTreeVerifyRead is a test hook invoked after the opened handle's size
// check and before the bounded read.
var beforeTreeVerifyRead func()

// HostVerifyFindingAgainstTree reports whether a finding's verbatim excerpt is true
// on disk at the cited path. Survey-grade observation registers a file without a
// citable body; the host resolves that by reading the working tree and checking the
// excerpt with the same file_region verifier a full read would use.
func HostVerifyFindingAgainstTree(roots evidence.CitationRoots, citedPath string, line int, excerpt string) bool {
	excerpt = strings.TrimSpace(excerpt)
	citedPath = strings.TrimSpace(citedPath)
	if excerpt == "" || citedPath == "" {
		return false
	}
	if !evidence.ExcerptMeaningful(excerpt) {
		return false
	}
	display, data, ok := presentFile(roots, citedPath)
	return ok && quotedAt(display, string(data), line, excerpt)
}

// presentFile reads the file a citation names as it is now.
func presentFile(roots evidence.CitationRoots, citedPath string) (display string, data []byte, ok bool) {
	roots = roots.Present()
	abs, display, ok := evidence.ResolveCitationFile(roots, citedPath)
	if !ok {
		return "", nil, false
	}
	data, ok = readTreeVerifyFile(roots, abs)
	return display, data, ok
}

func quotedAt(display, content string, line int, excerpt string) bool {
	prefixed := evidence.FormatReadBodyForVerification(content)
	rec := evidence.Record{Kind: "read", Shape: evidence.ShapeFileRegion, Path: display, Body: []string{prefixed}}
	if total := textfile.CountLines(content); total > 0 {
		rec.LineRanges = []evidence.LineRange{{Start: 1, End: total}}
	}
	matched, _ := evidence.VerifyFileRegion(rec, evidence.Claim{Path: display, Line: line, Excerpt: excerpt})
	return matched
}

func readTreeVerifyFile(roots evidence.CitationRoots, abs string) ([]byte, bool) {
	candidates := make([]string, 0, len(roots.Roots)+3)
	for _, r := range roots.Roots {
		if p := strings.TrimSpace(r.Path); p != "" {
			candidates = append(candidates, p)
		}
	}
	if p := strings.TrimSpace(roots.ProjectDir); p != "" {
		candidates = append(candidates, p)
	}
	for _, p := range []string{roots.Areas.Scratch, roots.Areas.Output} {
		if p != "" {
			candidates = append(candidates, p)
		}
	}
	cleanAbs := filepath.Clean(abs)
	resolvedAbs := cleanAbs
	if r, err := filepath.EvalSymlinks(filepath.Dir(cleanAbs)); err == nil {
		resolvedAbs = filepath.Join(filepath.Clean(r), filepath.Base(cleanAbs))
	}
	for _, rootDir := range candidates {
		cleanRoot := filepath.Clean(rootDir)
		rel, err := filepath.Rel(cleanRoot, cleanAbs)
		if err != nil || rel == "." || !filepath.IsLocal(rel) {
			resolvedRoot := cleanRoot
			if r, evalErr := filepath.EvalSymlinks(cleanRoot); evalErr == nil {
				resolvedRoot = filepath.Clean(r)
			}
			rel, err = filepath.Rel(resolvedRoot, resolvedAbs)
			if err != nil || rel == "." || !filepath.IsLocal(rel) {
				continue
			}
			cleanRoot = resolvedRoot
		}
		readRoot, err := fseffect.OpenReadRoot(cleanRoot)
		if err != nil {
			continue
		}
		f, err := readRoot.Open(rel)
		_ = readRoot.Close()
		if err != nil {
			return nil, false
		}
		data, ok := readBoundedTreeVerifyHandle(f)
		_ = f.Close()
		return data, ok
	}
	return nil, false
}

func readBoundedTreeVerifyHandle(f *os.File) ([]byte, bool) {
	data, _, ok := readBoundedTreeVerifyHandleWithReason(f)
	return data, ok
}

func readBoundedTreeVerifyHandleWithReason(f *os.File) ([]byte, string, bool) {
	info, err := f.Stat()
	if err != nil {
		return nil, fspath.UnreadReason(err), false
	}
	if info.IsDir() {
		return nil, "path is now a directory", false
	}
	if !info.Mode().IsRegular() {
		return nil, "path is not a regular file", false
	}
	if info.Size() > maxTreeVerifyBytes {
		return nil, "file exceeds verification size limit", false
	}
	if hook := beforeTreeVerifyRead; hook != nil {
		hook()
	}
	data, err := io.ReadAll(io.LimitReader(f, maxTreeVerifyBytes+1))
	if err != nil {
		return nil, fspath.UnreadReason(err), false
	}
	if int64(len(data)) > maxTreeVerifyBytes {
		return nil, "file exceeds verification size limit", false
	}
	return data, "", true
}
