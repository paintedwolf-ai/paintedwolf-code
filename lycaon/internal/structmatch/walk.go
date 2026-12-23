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
// Truncated reports that a limit ended the count. A parser failure is an error,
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
	capped, err := repomap.WalkSourceFiles(ctx, repomap.SourceWalkOptions{
		Root:         req.Root,
		MaxFiles:     req.MaxFiles,
		MaxFileBytes: repomap.DefaultWalkMaxFileBytes,
		PathIncluded: req.PathIncluded,
	}, func(relSlash, absPath string) error {
		matches, err := countFile(ctx, req, relSlash, absPath)
		if err != nil {
			return err
		}
		count += matches
		if count >= req.MaxMatches {
			return repomap.ErrWalkStop
		}
		return nil
	})
	if err != nil {
		return 0, false, err
	}
	return min(count, req.MaxMatches), count >= req.MaxMatches || capped, nil
}

// countFile skips files it cannot read or decode.
func countFile(ctx context.Context, req TreeRequest, relSlash, absPath string) (int, error) {
	if _, ok := SupportedLanguage(req.LangName, relSlash); !ok {
		return 0, nil
	}
	content, err := os.ReadFile(absPath)
	if err != nil {
		return 0, nil
	}
	doc, _, err := textfile.Open(content, textfile.LimitsForRaw(repomap.DefaultWalkMaxFileBytes))
	if err != nil {
		return 0, nil
	}
	count := 0
	err = search(ctx, request{
		langName: req.LangName, filename: relSlash, source: []byte(doc.Text()), pattern: req.Pattern,
	}, func(*gotreesitter.Node, *matchEnv) { count++ })
	return count, err
}
