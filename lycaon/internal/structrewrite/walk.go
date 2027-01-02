package structrewrite

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/textfile"
)

const defaultWalkMaxMatches = 1000

// WalkSearch searches supported source files in path order.
// Truncated reports that the result is incomplete: a limit ended the search or
// a file could not be read. Parser failures return an error rather than an
// empty match set.
func WalkSearch(ctx context.Context, req WalkRequest) (files []FileMatches, truncated bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			files, truncated, err = nil, false, sourceAnalysisRecovered("walk search", req.LangName, 0, r)
		}
	}()
	pattern := strings.TrimSpace(req.Pattern)
	if pattern == "" {
		return nil, false, fmt.Errorf("pattern required")
	}
	if strings.TrimSpace(req.LangName) != "" {
		if _, ok := SupportedLanguage(req.LangName, ""); !ok {
			return nil, false, &ErrLanguageUnknown{Name: req.LangName}
		}
	}
	maxFiles := req.MaxFiles
	if maxFiles <= 0 {
		maxFiles = repomap.DefaultWalkMaxFiles
	}
	maxMatches := req.MaxMatches
	if maxMatches <= 0 {
		maxMatches = defaultWalkMaxMatches
	}

	var (
		out          []FileMatches
		totalMatches int
		matchTrunc   bool
		unread       bool
		searchErr    error
	)

	stats, walkErr := repomap.WalkSourceFiles(ctx, repomap.SourceWalkOptions{
		Root:         req.Root,
		Subpaths:     req.Subpaths,
		Recursive:    req.Recursive,
		MaxFiles:     maxFiles,
		MaxFileBytes: repomap.DefaultWalkMaxFileBytes,
		PathIncluded: req.PathIncluded,
	}, func(relSlash, absPath string) error {
		if matchTrunc {
			return repomap.ErrWalkStop
		}
		fileOut, fileUnread, perr := searchFile(ctx, req, relSlash, absPath, maxMatches-totalMatches)
		if perr != nil {
			searchErr = perr
			return repomap.ErrWalkStop
		}
		if fileUnread {
			unread = true
		}
		if len(fileOut.Matches) == 0 {
			return nil
		}
		out = append(out, fileOut)
		totalMatches += len(fileOut.Matches)
		if totalMatches >= maxMatches {
			matchTrunc = true
			return repomap.ErrWalkStop
		}
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, repomap.ErrWalkStop) {
		return nil, false, walkErr
	}
	if searchErr != nil {
		return nil, false, searchErr
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	truncated = matchTrunc || stats.FilesCapHit || stats.UnobservedFiles > 0 || unread
	return out, truncated, nil
}

func searchFile(ctx context.Context, req WalkRequest, relSlash, absPath string, room int) (out FileMatches, unread bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			out, unread, err = FileMatches{}, false, sourceAnalysisRecovered("file search for "+relSlash, req.LangName, 0, r)
		}
	}()
	if room <= 0 {
		return FileMatches{}, false, nil
	}
	if _, ok := SupportedLanguage(req.LangName, relSlash); !ok {
		return FileMatches{}, false, nil
	}
	content, err := os.ReadFile(absPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return FileMatches{}, false, nil
		}
		return FileMatches{}, true, nil
	}
	doc, _, err := textfile.Open(content, textfile.LimitsForRaw(repomap.DefaultWalkMaxFileBytes))
	if err != nil {
		return FileMatches{}, true, nil
	}
	res, err := Run(ctx, Request{
		LangName: req.LangName,
		Filename: relSlash,
		Source:   []byte(doc.Text()),
		Pattern:  req.Pattern,
	})
	if err != nil {
		return FileMatches{}, false, err
	}
	if len(res.Matches) == 0 {
		return FileMatches{}, false, nil
	}
	matches := res.Matches
	if len(matches) > room {
		matches = matches[:room]
	}
	return FileMatches{Path: relSlash, Language: res.Language, Matches: matches}, false, nil
}
