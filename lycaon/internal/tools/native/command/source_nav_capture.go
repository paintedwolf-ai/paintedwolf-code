package command

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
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

	dirRel := filepath.ToSlash(filepath.Dir(filepath.FromSlash(rel)))
	if dirRel == "" {
		dirRel = "."
	}
	areaCtx, cancel := context.WithTimeout(ctx, sourcenav.DefaultForegroundBudget)
	defer cancel()
	area := collectBoundedAreaRead(areaCtx, root.ID, root.Path, viewID, dirRel, rel, pin.SHA256, fact.StartLine, fact.EndLine, buf)
	if area.ObservedLines > 0 {
		run.tc.Effects.Out.Facts.SourceNav.AreaReads = append(run.tc.Effects.Out.Facts.SourceNav.AreaReads, area)
	}
}

func collectBoundedAreaRead(
	ctx context.Context,
	rootID, rootPath, viewID, dirRel, fileRel, revision string,
	firstLine, lastLine int,
	captured []byte,
) guidance.SourceNavAreaRead {
	if ctx.Err() != nil {
		return guidance.SourceNavAreaRead{}
	}
	var absDir string
	if dirRel == "." || dirRel == "" {
		absDir = rootPath
	} else {
		absDir = filepath.Join(rootPath, filepath.FromSlash(dirRel))
	}
	// Never disclose denied neighbors or guides: filter every entry through
	// the agent policy path classifier for this root.
	allowPath := confine.AgentPolicyClassifier(rootPath)
	f, err := os.Open(absDir)
	if err != nil {
		return guidance.SourceNavAreaRead{}
	}
	defer func() { _ = f.Close() }()

	// Bounded single-batch ReadDir(maxAreaDirEntries+1) avoids reading giant
	// directories into memory and detects truncation so counts are never
	// reported as exact when truncated.
	entries, err := f.ReadDir(maxAreaDirEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return guidance.SourceNavAreaRead{}
	}
	truncated := len(entries) > maxAreaDirEntries
	if truncated {
		entries = entries[:maxAreaDirEntries]
	}

	var directFiles, directDirs int
	var samples []string
	for _, e := range entries {
		if ctx.Err() != nil {
			return guidance.SourceNavAreaRead{}
		}
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		entryAbs := filepath.Join(absDir, name)
		if _, allowed := allowPath(entryAbs); !allowed {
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

	lang := ""
	var declaredCallables []string
	if g := filekind.GrammarForPath(fileRel); g != nil {
		lang = strings.ToLower(strings.TrimSpace(g.Name))
		if filekind.IsCallableLanguage(lang) && len(captured) > 0 && ctx.Err() == nil {
			declaredCallables = extractDeclaredCallables(ctx, fileRel, lang, captured)
		}
	}
	observedLines := 0
	if firstLine > 0 && lastLine >= firstLine {
		observedLines = lastLine - firstLine + 1
	}
	return guidance.SourceNavAreaRead{
		RootID:            rootID,
		ViewID:            viewID,
		Dir:               dirRel,
		Path:              fileRel,
		Revision:          revision,
		FirstLine:         firstLine,
		LastLine:          lastLine,
		ObservedLines:     observedLines,
		DirectFiles:       directFiles,
		DirectDirs:        directDirs,
		CountsTruncated:   truncated,
		SampleNames:       samples,
		NearestGuides:     findNearestGuides(ctx, rootPath, dirRel, allowPath),
		Language:          lang,
		DeclaredCallables: declaredCallables,
	}
}

func extractDeclaredCallables(ctx context.Context, relPath, lang string, src []byte) []string {
	out := repomap.TagsFromBytes(ctx, relPath, src)
	if out.Failure != nil || len(out.Callables) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(out.Callables))
	names := make([]string, 0, len(out.Callables))
	for _, c := range out.Callables {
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

func findNearestGuides(ctx context.Context, rootPath, dirRel string, allowPath func(string) (string, bool)) []string {
	if rootPath == "" || ctx.Err() != nil {
		return nil
	}
	cur := filepath.Clean(dirRel)
	if cur == "" {
		cur = "."
	}
	var guides []string
	seen := make(map[string]bool)
	for depth := 0; depth < 16; depth++ {
		if ctx.Err() != nil {
			break
		}
		var absDir string
		if cur == "." {
			absDir = rootPath
		} else {
			absDir = filepath.Join(rootPath, cur)
		}
		for _, candidate := range []string{"AGENTS.md", "README.md", "README"} {
			full := filepath.Join(absDir, candidate)
			if allowPath != nil {
				if _, allowed := allowPath(full); !allowed {
					continue
				}
			}
			if info, err := os.Stat(full); err == nil && !info.IsDir() {
				rel := candidate
				if cur != "." {
					rel = filepath.ToSlash(filepath.Join(cur, candidate))
				}
				if !seen[rel] {
					seen[rel] = true
					guides = append(guides, rel)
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
