package gitexec

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/gitengine"
	"github.com/lycaon/lycaon/internal/hostos"
)

func resolveLFSPath() (string, error) {
	path, err := gitengine.LFSPath()
	if err != nil {
		return "", err
	}
	st, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if st.IsDir() || !(hostos.Host{}).Conventions().Executable(st.Mode()) {
		return "", os.ErrNotExist
	}
	return path, nil
}

// lfsFilterArgs returns transient filter settings when the helper is available.
func (e execution) lfsFilterArgs() []string {
	path, err := e.lfsPath()
	if err != nil || path == "" {
		return nil
	}
	// Filter commands require a quoted path; %f remains a separate placeholder.
	q := shellQuote(path)
	return []string{
		"-c", "filter.lfs.clean=" + q + " clean -- %f",
		"-c", "filter.lfs.smudge=" + q + " smudge -- %f",
		"-c", "filter.lfs.process=" + q + " filter-process",
		"-c", "filter.lfs.required=true",
		// For a remote in a folder git-lfs starts itself, by default from PATH.
		"-c", "lfs.customtransfer.lfs-standalone-file.path=" + path,
		"-c", "lfs.customtransfer.lfs-standalone-file.args=standalone-file",
	}
}

// lfsAlias runs the bundled git-lfs as a Git command. Git resolves an alias it
// has no program for, so the name must not be one a PATH could provide.
const lfsAlias = "painted-wolf-lfs"

// RunLFS runs a git-lfs command through the same boundary as Run, or reports
// os.ErrNotExist when no helper is bundled.
func RunLFS(ctx context.Context, projectDir string, args []string, opts Opts) ([]byte, int, error) {
	return RunLFSTo(ctx, projectDir, args, opts, nil)
}

// RunLFSTo is RunLFS with stdout streamed to a sink and separate diagnostics.
func RunLFSTo(ctx context.Context, projectDir string, args []string, opts Opts, stdout io.Writer) ([]byte, int, error) {
	e := productionExecution()
	path, err := e.lfsPath()
	if err != nil {
		return nil, -1, err
	}
	opts.ExtraConfig = append(append([]string{}, opts.ExtraConfig...), "alias."+lfsAlias+"=!"+shellQuote(path))
	return e.run(ctx, projectDir, append([]string{lfsAlias}, args...), opts, stdout)
}

// shellQuote renders path as a single POSIX shell word, with slash
// separators the toolchain's shell reads on every platform.
func shellQuote(path string) string {
	s := filepath.ToSlash(path)
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
