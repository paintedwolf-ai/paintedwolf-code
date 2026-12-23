package projectpaths

import (
	"context"
	"errors"
	"io/fs"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/tools"
)

// PresentOutput makes the file at rel readable. A folder needs nothing done;
// it is recorded so that the reply can say how many files it no longer holds.
func PresentOutput(ctx context.Context, tc tools.ToolContext, rel string) error {
	if scratch.OutputFolderRel(rel) {
		noteOutputFolder(tc, rel)
		return nil
	}
	if tc.Host.SessionOutputViews == nil {
		return nil
	}
	return tc.Host.SessionOutputViews.VerifyAndRepairView(ctx, tc.Identity.SessionID, filepath.Clean(tc.Host.SessionOutputDir), rel)
}

// PresentPythonOutput serves a guest read or listing. A name without a file is
// left to the read.
func PresentPythonOutput(ctx context.Context, tc tools.ToolContext, rel string) error {
	if err := PresentOutput(ctx, tc, rel); err != nil && !namesNoOutput(err) {
		return err
	}
	return nil
}

func namesNoOutput(err error) bool {
	return errors.Is(err, outputviews.ErrOutputViewNotFound) || errors.Is(err, fs.ErrNotExist)
}

func noteOutputFolder(tc tools.ToolContext, rel string) {
	rel = strings.Trim(filepath.ToSlash(rel), "/")
	if rel == "." {
		rel = ""
	}
	tc.Effects.Out.WithLock(func(out *tools.ToolInvocationOut) {
		out.Facts = out.Facts.WithOutputFolder(rel)
	})
}

// The path below the folder ends where a pattern begins.
const outputBelow = `["']?(/[A-Za-z0-9._/-]*)?([*?[])?`

var outputVariable = regexp.MustCompile(`\$(?:` + projectroot.VirtualOutputLabel + `\b|\{` + projectroot.VirtualOutputLabel + `\})` + outputBelow)

// PresentOutputInCommand makes the files of @output that the command of a
// started program names readable, and records the folders it names. The
// program finds a released file missing, so its folder is recorded too. What
// the program opens beyond that is not observed.
func PresentOutputInCommand(ctx context.Context, tc tools.ToolContext, commandLine string) error {
	named := outputVariable.FindAllStringSubmatch(commandLine, -1)
	if dir := strings.TrimSpace(tc.Host.SessionOutputDir); dir != "" {
		spelled := regexp.MustCompile(regexp.QuoteMeta(filepath.Clean(dir)) + `\b` + outputBelow)
		named = append(named, spelled.FindAllStringSubmatch(commandLine, -1)...)
	}
	for _, match := range named {
		rel := match[1]
		if match[2] != "" {
			rel = rel[:strings.LastIndex(rel, "/")+1]
		}
		rel = strings.Trim(rel, "/")
		err := PresentOutput(ctx, tc, rel)
		var gone *outputviews.GoneOutputError
		switch {
		case err == nil, namesNoOutput(err):
		case errors.As(err, &gone):
			if gone.Released {
				noteOutputFolder(tc, path.Dir(rel))
			}
		default:
			return err
		}
	}
	return nil
}
