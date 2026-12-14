package command

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourcenav"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

const (
	maxAreaSampleNames = 6
	maxAreaDirEntries  = 256
)

// recordSourceNavReadDelivery captures typed CT04 read and area observations
// from one confirmed mapped command source delivery on an attached root.
func recordSourceNavReadDelivery(ctx context.Context, run *programRun, pin toolcontract.SourcePin, captured []byte, obs evidence.DeliveredSourceObservation) {
	if run == nil || run.tc.Effects.Out == nil || len(captured) == 0 || len(captured) > sourcenav.MaxRevisionBytes {
		return
	}
	if !strings.HasPrefix(pin.SourceID, "disk:") || strings.TrimSpace(pin.SHA256) == "" {
		return
	}
	location, ok := run.tc.ResolveSourceCapture(pin.SourceID)
	if !ok {
		return
	}
	absPath := filepath.Join(location.Disk.Root, location.Disk.Rel)
	root, rel, inside := run.tc.SourceLocation(absPath)
	if !inside || rel == "" {
		return
	}
	fact := obs.Record().SourceDelivery
	if fact.StartLine < 1 || fact.EndLine < fact.StartLine {
		return
	}
	viewID := strings.TrimSpace(string(run.tc.Source.ProjectRootBranches[root.ID]))
	if viewID == "" {
		viewID = strings.TrimSpace(string(run.tc.Source.ProjectSourceBranch))
	}
	if viewID == "" {
		viewID = "primary"
	}
	buf := make([]byte, len(captured))
	copy(buf, captured)

	run.tc.Effects.Out.Facts.SourceNav.Reads = append(run.tc.Effects.Out.Facts.SourceNav.Reads, guidance.SourceNavReadWindow{
		RootID:      root.ID,
		ViewID:      viewID,
		Path:        rel,
		Revision:    pin.SHA256,
		FirstLine:   fact.StartLine,
		LastLine:    fact.EndLine,
		SourceBytes: buf,
	})

	// Bound aggregate producer work across all deliveries in one command
	// invocation to a single foreground budget rather than 25 ms per window.
	if run.sourceNavDeadline.IsZero() {
		run.sourceNavDeadline = time.Now().Add(sourcenav.DefaultForegroundBudget)
	}
	if time.Now().After(run.sourceNavDeadline) {
		return
	}
	areaCtx, cancel := context.WithDeadline(ctx, run.sourceNavDeadline)
	defer cancel()

	dirRel := filepath.ToSlash(filepath.Dir(filepath.FromSlash(rel)))
	if dirRel == "" {
		dirRel = "."
	}
	// Bind directory listing strictly to the captured view's root; never mix
	// live workspace disk metadata into a non-primary overlay view.
	viewRoot := filepath.Clean(location.Disk.Root)
	allowDiskMetadata := viewRoot != "" && (viewID == "primary" || viewRoot != filepath.Clean(root.Path))
	allowRead := func(targetAbs string) bool {
		return run.tc.CheckPathPolicy(areaCtx, targetAbs, false) == nil
	}
	area := collectBoundedAreaRead(areaCtx, areaReadInput{
		rootID:            root.ID,
		viewRoot:          viewRoot,
		viewID:            viewID,
		dirRel:            dirRel,
		fileRel:           rel,
		revision:          pin.SHA256,
		firstLine:         fact.StartLine,
		lastLine:          fact.EndLine,
		captured:          buf,
		allowDiskMetadata: allowDiskMetadata,
		allowRead:         allowRead,
	})
	if area.ObservedLines > 0 {
		run.tc.Effects.Out.Facts.SourceNav.AreaReads = append(run.tc.Effects.Out.Facts.SourceNav.AreaReads, area)
	}
}

type areaReadInput struct {
	rootID            string
	viewRoot          string
	viewID            string
	dirRel            string
	fileRel           string
	revision          string
	firstLine         int
	lastLine          int
	captured          []byte
	allowDiskMetadata bool
	allowRead         func(absPath string) bool
}

func collectBoundedAreaRead(ctx context.Context, in areaReadInput) guidance.SourceNavAreaRead {
	if ctx.Err() != nil || in.firstLine < 1 || in.lastLine < in.firstLine {
		return guidance.SourceNavAreaRead{}
	}
	observedLines := in.lastLine - in.firstLine + 1

	var directFiles, directDirs int
	var countsKnown, truncated bool
	var samples []string
	var guides []string

	if in.allowDiskMetadata && in.viewRoot != "" {
		if rootFS, err := os.OpenRoot(in.viewRoot); err == nil {
			defer func() { _ = rootFS.Close() }()
			directFiles, directDirs, countsKnown, truncated, samples = collectAuthorizedDirEntries(ctx, rootFS, in.viewRoot, in.dirRel, in.allowRead)
			if ctx.Err() != nil {
				return guidance.SourceNavAreaRead{}
			}
			guides = findNearestGuides(ctx, rootFS, in.viewRoot, in.dirRel, in.allowRead)
		}
	}

	lang := ""
	var declaredCallables []string
	if g := filekind.GrammarForPath(in.fileRel); g != nil {
		lang = strings.ToLower(strings.TrimSpace(g.Name))
		if filekind.IsCallableLanguage(lang) && len(in.captured) > 0 && ctx.Err() == nil {
			declaredCallables = extractDeclaredCallablesInRange(ctx, in.fileRel, lang, in.captured, in.firstLine, in.lastLine)
		}
	}

	return guidance.SourceNavAreaRead{
		RootID:            in.rootID,
		ViewID:            in.viewID,
		Dir:               in.dirRel,
		Path:              in.fileRel,
		Revision:          in.revision,
		FirstLine:         in.firstLine,
		LastLine:          in.lastLine,
		ObservedLines:     observedLines,
		DirectFiles:       directFiles,
		DirectDirs:        directDirs,
		CountsKnown:       countsKnown,
		CountsTruncated:   truncated,
		SampleNames:       samples,
		NearestGuides:     guides,
		Language:          lang,
		DeclaredCallables: declaredCallables,
	}
}

// noSymlinkAncestors verifies that every component of rel under rootFS is a
// real directory (never a symlink) before listing or probing guides.
func noSymlinkAncestors(rootFS *os.Root, dirRel string) (string, bool) {
	clean := filepath.Clean(filepath.FromSlash(dirRel))
	if clean == "" || clean == "." {
		return ".", true
	}
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", false
	}
	parts := strings.Split(clean, string(filepath.Separator))
	cur := ""
	for _, p := range parts {
		if p == "" || p == "." {
			continue
		}
		if cur == "" {
			cur = p
		} else {
			cur = filepath.Join(cur, p)
		}
		info, err := rootFS.Lstat(cur)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return "", false
		}
	}
	return clean, true
}

func collectAuthorizedDirEntries(
	ctx context.Context,
	rootFS *os.Root,
	viewRoot, dirRel string,
	allowRead func(absPath string) bool,
) (directFiles, directDirs int, countsKnown, truncated bool, samples []string) {
	relDir, ok := noSymlinkAncestors(rootFS, dirRel)
	if !ok {
		return 0, 0, false, false, nil
	}
	var absDir string
	if relDir == "." {
		absDir = viewRoot
	} else {
		absDir = filepath.Join(viewRoot, relDir)
	}
	f, err := rootFS.Open(relDir)
	if err != nil {
		return 0, 0, false, false, nil
	}
	defer func() { _ = f.Close() }()

	// Bounded single-batch ReadDir(maxAreaDirEntries+1) avoids reading giant
	// directories into memory and detects truncation so counts are never
	// reported as exact when truncated.
	entries, err := f.ReadDir(maxAreaDirEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, 0, false, false, nil
	}
	truncated = len(entries) > maxAreaDirEntries
	if truncated {
		entries = entries[:maxAreaDirEntries]
	}

	for _, e := range entries {
		if ctx.Err() != nil {
			return 0, 0, false, false, nil
		}
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		// Never disclose symlinked entries.
		if e.Type()&os.ModeSymlink != 0 {
			continue
		}
		entryAbs := filepath.Join(absDir, name)
		if allowRead != nil && !allowRead(entryAbs) {
			continue
		}
		if e.IsDir() {
			directDirs++
		} else {
			directFiles++
		}
		if len(samples) < maxAreaSampleNames {
			samples = append(samples, name)
		}
	}
	sort.Strings(samples)
	return directFiles, directDirs, true, truncated, samples
}

// extractDeclaredCallablesInRange extracts deduplicated callable declaration
// names whose source span overlaps the delivered line range [firstLine, lastLine].
func extractDeclaredCallablesInRange(ctx context.Context, relPath, lang string, src []byte, firstLine, lastLine int) []string {
	if firstLine < 1 || lastLine < firstLine {
		return nil
	}
	out := repomap.TagsFromBytes(ctx, relPath, src)
	if out.Failure != nil || len(out.Callables) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(out.Callables))
	names := make([]string, 0, len(out.Callables))
	for _, c := range out.Callables {
		if c.FirstLine < 1 || c.LastLine < c.FirstLine {
			continue
		}
		if c.LastLine < firstLine || c.FirstLine > lastLine {
			continue
		}
		norm := filekind.NormalizeIdentifier(lang, c.Name)
		if norm == "" {
			continue
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		names = append(names, c.Name)
	}
	return names
}

func findNearestGuides(ctx context.Context, rootFS *os.Root, viewRoot, dirRel string, allowRead func(absPath string) bool) []string {
	if rootFS == nil || viewRoot == "" || ctx.Err() != nil {
		return nil
	}
	cur, ok := noSymlinkAncestors(rootFS, dirRel)
	if !ok {
		return nil
	}
	var guides []string
	seen := make(map[string]bool)
	for depth := 0; depth < 16; depth++ {
		if ctx.Err() != nil {
			break
		}
		var absDir string
		if cur == "." {
			absDir = viewRoot
		} else {
			absDir = filepath.Join(viewRoot, cur)
		}
		for _, candidate := range []string{"AGENTS.md", "README.md", "README"} {
			full := filepath.Join(absDir, candidate)
			if allowRead != nil && !allowRead(full) {
				continue
			}
			relPath := candidate
			if cur != "." {
				relPath = filepath.Join(cur, candidate)
			}
			// Use rootFS.Lstat + IsRegular so symlinked ancestors or guides are never disclosed.
			if info, err := rootFS.Lstat(relPath); err == nil && info.Mode().IsRegular() {
				slashRel := filepath.ToSlash(relPath)
				if !seen[slashRel] {
					seen[slashRel] = true
					guides = append(guides, slashRel)
				}
			}
		}
		if cur == "." || len(guides) >= 2 {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return guides
}
