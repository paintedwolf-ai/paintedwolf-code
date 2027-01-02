package hostcmd

import "github.com/lycaon/lycaon/internal/exec"

// IOParams carries optional env and redirection settings.
type IOParams struct {
	InlineEnv map[string]string
	Redirect  *exec.RedirectSpec
	EnvKeys   []string
}
