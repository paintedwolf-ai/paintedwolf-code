package structmatch

import (
	"context"
	"os"
	"strings"

	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/odvcencio/gotreesitter"
)

// TreeRequest counts one pattern's matches under Root.
type TreeRequest struct {
	Root, Pattern string
	LangName      string // empty detects the grammar of each file
	MaxFiles      int
	MaxMatches    int
	// PathIncluded filters repo-relative paths.
	PathIncluded func(relSlash string, isDir bool) bool
}

// CountMatches counts matches in the supported source files under a root.
// Truncated reports that there may be more: a limit ended the count or a file
// could not be read. A parser failure is an error,
// not a count of zero.
func CountMatches(ctx context.Context, req TreeRequest) (count int, truncated bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			count, truncated, err = 0, false, sourceAnalysisRecovered("tree search", req.LangName, 0, r)
		}
	}()
	if strings.TrimSpace(req.LangName) != "" {
		if _, ok := SupportedLanguage(req.LangName, ""); !ok {
			return 0, false, &ErrLanguageUnknown{Name: req.LangName}
		}
	}
	unread := false
	capped, err := repomap.WalkSourceFiles(ctx, repomap.SourceWalkOptions{
		Root:         req.Root,
		MaxFiles:     req.MaxFiles,
		MaxFileBytes: repomap.DefaultWalkMaxFileBytes,
		PathIncluded: req.PathIncluded,
	}, func(relSlash, absPath string) error {
		if _, ok := SupportedLanguage(req.LangName, relSlash); !ok {
			return nil
		}
		source, ok := readSource(absPath)
		if !ok {
			unread = true
			return nil
		}
		err := search(ctx, request{
			langName: req.LangName, filename: relSlash, source: source, pattern: req.Pattern,
		}, func(*gotreesitter.Node, *matchEnv) { count++ })
		if err != nil {
			return err
		}
		if count >= req.MaxMatches {
			return repomap.ErrWalkStop
		}
		return nil
	})
	if err != nil {
		return 0, false, err
	}
	return min(count, req.MaxMatches), count >= req.MaxMatches || capped || unread, nil
}

func readSource(path string) ([]byte, bool) {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	doc, _, err := textfile.Open(content, textfile.LimitsForRaw(repomap.DefaultWalkMaxFileBytes))
	if err != nil {
		return nil, false
	}
	return []byte(doc.Text()), true
}
