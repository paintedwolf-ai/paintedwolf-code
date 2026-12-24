package search

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

const (
	// codeDraftOverlayMaxDocs bounds how many dirty editor drafts are
	// materialized for a single searched root in one code-search leg.
	codeDraftOverlayMaxDocs = 256
	// codeDraftOverlayMaxTotalBytes bounds total materialized dirty draft bytes
	// across one searched root in one code-search leg.
	codeDraftOverlayMaxTotalBytes int64 = 8 << 20
)

// CodeDraft is an authorized caller's unsaved editor buffer for one path
// inside a searched project root.
type CodeDraft struct {
	Path    string
	Content string
}

// CodeDraftOverlay pairs materialized dirty buffers with the exact paths of
// dirty drafts omitted by row, per-document byte, or total materialized byte
// caps so the code leg excludes stale on-disk bytes and reports skipped files.
type CodeDraftOverlay struct {
	Drafts       []CodeDraft
	OmittedPaths []string
}

// CodeDraftProvider returns bounded active dirty editor drafts visible to ctx
// for one (projectID, rootID) pair. Implementations must derive caller and
// workspace authorization from ctx/request rather than trusting IDs alone.
type CodeDraftProvider func(ctx context.Context, projectID, rootID string, maxDocs int, maxDocBytes, maxTotalBytes int64) (CodeDraftOverlay, error)

// unsavedText is what a reader of one root sees in place of the saved text of
// its open documents. Search and replacement both read through it.
type unsavedText struct {
	texts map[string]string
	// omitted paths have unsaved text that exceeds a cap, so neither their
	// saved nor their unsaved text may be read.
	omitted map[string]bool
	listed  map[string]bool
}

func (drafts CodeDraftProvider) unsavedText(ctx context.Context, gen codeGeneration, paths pathGlobFilter, excludes dependencyDirs, maxBytes, totalCap int64) (*unsavedText, error) {
	out := &unsavedText{texts: map[string]string{}, omitted: map[string]bool{}, listed: map[string]bool{}}
	if drafts == nil || gen.ephemeral {
		return out, nil
	}
	if totalCap <= 0 {
		totalCap = codeDraftOverlayMaxTotalBytes
	}
	overlay, err := drafts(ctx, gen.root.ProjectID, gen.rootID, codeDraftOverlayMaxDocs, maxBytes, totalCap)
	if err != nil {
		return nil, fmt.Errorf("read unsaved text: %w", err)
	}
	selected := func(rel string) bool {
		return validExactDraftRelPath(rel) && !underDependencyDir(rel, excludes) && paths.allowsCode(rel)
	}
	for _, rel := range overlay.OmittedPaths {
		if selected(rel) {
			out.omitted[rel] = true
		}
	}
	var totalBytes int64
	for _, d := range overlay.Drafts {
		if !selected(d.Path) {
			continue
		}
		size := int64(len(d.Content))
		if (maxBytes > 0 && size > maxBytes) || len(out.texts) >= codeDraftOverlayMaxDocs || totalBytes+size > totalCap {
			out.omitted[d.Path] = true
			continue
		}
		totalBytes += size
		out.texts[d.Path] = d.Content
	}
	return out, nil
}

// at returns the unsaved text of a listed file, or nil when its saved text counts.
func (u *unsavedText) at(rel string) (text *string, omitted bool) {
	if u == nil {
		return nil, false
	}
	if unsaved, ok := u.texts[rel]; ok {
		u.listed[rel] = true
		return &unsaved, false
	}
	return nil, u.omitted[rel]
}

// unlisted returns the documents that have unsaved text and no indexed file.
func (u *unsavedText) unlisted(gen codeGeneration) []codeScanJob {
	var jobs []codeScanJob
	for rel, text := range u.texts {
		if !u.listed[rel] {
			jobs = append(jobs, codeScanJob{content: true, draft: &text, file: codeFile{root: gen.root, rootID: gen.rootID, rel: rel,
				abs: filepath.Join(gen.rootPath, filepath.FromSlash(rel))}})
		}
	}
	slices.SortFunc(jobs, func(a, b codeScanJob) int { return strings.Compare(a.file.rel, b.file.rel) })
	return jobs
}

// validExactDraftRelPath validates a root-relative POSIX path without trimming
// whitespace or rewriting literal backslashes, preserving exact filename
// identity so distinct POSIX filenames cannot collide.
func validExactDraftRelPath(rel string) bool {
	if rel == "" || strings.ContainsRune(rel, '\x00') || strings.HasPrefix(rel, "/") {
		return false
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}
