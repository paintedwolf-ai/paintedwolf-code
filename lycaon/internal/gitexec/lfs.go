package gitexec

import (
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
	}
}

// shellQuote renders path as a single POSIX shell word, with slash
// separators the toolchain's shell reads on every platform.
func shellQuote(path string) string {
	s := filepath.ToSlash(path)
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
