package command

import (
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/sourcenav"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

const (
	maxAreaSampleNames = 6
	maxAreaDirEntries  = 256
)

// recordSourceNavReadDelivery captures typed CT04 read and area observations
// from one confirmed mapped command source delivery on an attached root.
func recordSourceNavReadDelivery(run *programRun, pin toolcontract.SourcePin, captured []byte, obs evidence.DeliveredSourceObservation) {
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
	if dirRel == "." {
		dirRel = "."
	}
	area := collectBoundedAreaRead(root.ID, root.Path, viewID, dirRel, rel, fact.EndLine-fact.StartLine+1)
	if area.ObservedLines > 0 {
		run.tc.Effects.Out.Facts.SourceNav.AreaReads = append(run.tc.Effects.Out.Facts.SourceNav.AreaReads, area)
	}
}

func collectBoundedAreaRead(rootID, rootPath, viewID, dirRel, fileRel string, observedLines int) guidance.SourceNavAreaRead {
	var absDir string
	if dirRel == "." || dirRel == "" {
		absDir = rootPath
	} else {
		absDir = filepath.Join(rootPath, filepath.FromSlash(dirRel))
	}
	entries, err := os.ReadDir(absDir)
	if err != nil {
		return guidance.SourceNavAreaRead{}
	}
	var directFiles, directDirs int
	var samples []string
	for i, e := range entries {
		if i >= maxAreaDirEntries {
			break
		}
		name := e.Name()
		if strings.HasPrefix(name, ".") {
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
	if g := filekind.GrammarForPath(fileRel); g != nil {
		lang = strings.ToLower(strings.TrimSpace(g.Name))
	}
	return guidance.SourceNavAreaRead{
		RootID:        rootID,
		ViewID:        viewID,
		Dir:           dirRel,
		Path:          fileRel,
		ObservedLines: observedLines,
		DirectFiles:   directFiles,
		DirectDirs:    directDirs,
		SampleNames:   samples,
		NearestGuides: findNearestGuides(rootPath, dirRel),
		Language:      lang,
	}
}

func findNearestGuides(rootPath, dirRel string) []string {
	if rootPath == "" {
		return nil
	}
	cur := filepath.Clean(dirRel)
	if cur == "" {
		cur = "."
	}
	var guides []string
	seen := make(map[string]bool)
	for {
		var absDir string
		if cur == "." {
			absDir = rootPath
		} else {
			absDir = filepath.Join(rootPath, cur)
		}
		for _, candidate := range []string{"AGENTS.md", "README.md", "README"} {
			full := filepath.Join(absDir, candidate)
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
