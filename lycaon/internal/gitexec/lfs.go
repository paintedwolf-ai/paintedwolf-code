package gitexec

import (
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/gitengine"
	"github.com/lycaon/lycaon/internal/hostos"
	"github.com/lycaon/lycaon/internal/hostsyntax"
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
	// git expands %f in a filter command and hands the rest to a shell.
	program := filepath.ToSlash(path)
	return []string{
		"-c", "filter.lfs.clean=" + hostsyntax.GitFilterCommand([]string{program, "clean", "--"}, "%f"),
		"-c", "filter.lfs.smudge=" + hostsyntax.GitFilterCommand([]string{program, "smudge", "--"}, "%f"),
		"-c", "filter.lfs.process=" + hostsyntax.GitFilterCommand([]string{program, "filter-process"}),
		"-c", "filter.lfs.required=true",
	}
}
