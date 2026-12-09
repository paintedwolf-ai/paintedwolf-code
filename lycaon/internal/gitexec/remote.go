package gitexec

import (
	"context"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/exec"
)

const remoteQueryTimeout = 10 * time.Second

const defaultRemoteName = "origin"

// remoteURLFor derives the credential target from arguments and repository state.
func (e execution) remoteURLFor(ctx context.Context, repoDir string, args []string) string {
	name := remoteNameFromArgs(args)
	if name == "" {
		name = e.upstreamRemoteName(ctx, repoDir)
	}
	if name == "" {
		name = defaultRemoteName
	}
	if looksLikeURL(name) {
		return name
	}
	out, ok := e.runRemoteQuery(ctx, repoDir, []string{"remote", "get-url", name})
	if !ok {
		return ""
	}
	return firstNonEmptyLine(out)
}

// remoteNameFromArgs reads positions defined by each command grammar.
func remoteNameFromArgs(args []string) string {
	if len(args) == 0 {
		return ""
	}
	switch args[0] {
	case "clone":
		for _, a := range args[1:] {
			if looksLikeURL(a) {
				return a
			}
		}
		return ""
	case "push", "pull", "fetch", "ls-remote":
	default:
		return ""
	}
	for i := 1; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			if i+1 < len(args) {
				return args[i+1]
			}
			return ""
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		return a
	}
	return ""
}

func (e execution) upstreamRemoteName(ctx context.Context, repoDir string) string {
	out, ok := e.runRemoteQuery(ctx, repoDir, []string{"rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}"})
	if !ok {
		return ""
	}
	upstream := firstNonEmptyLine(out)
	name, _, found := strings.Cut(upstream, "/")
	if !found {
		return ""
	}
	return strings.TrimSpace(name)
}

// looksLikeURL recognizes transport syntax in a structured argument.
func looksLikeURL(s string) bool {
	if strings.Contains(s, "://") {
		return true
	}
	if closeIdx := strings.Index(s, "]:"); closeIdx > 1 {
		return !strings.Contains(s[:closeIdx], "/")
	}
	// SCP-style syntax places the colon before any slash.
	if i := strings.Index(s, ":"); i > 0 {
		return !strings.Contains(s[:i], "/")
	}
	return false
}

func (e execution) runRemoteQuery(ctx context.Context, repoDir string, args []string) ([]byte, bool) {
	bin, err := e.binaryPath()
	if err != nil {
		return nil, false
	}
	toolchain, err := toolchainEnv(bin)
	if err != nil {
		return nil, false
	}
	prefix, err := e.neutralizeArgs(e.resolveSSHCommand(ctx))
	if err != nil {
		return nil, false
	}
	queryCtx, cancel := context.WithTimeout(ctx, remoteQueryTimeout)
	defer cancel()

	out, code, err := exec.Run(queryCtx, bin, append(append([]string{}, prefix...), args...), exec.ExecOpts{
		Launch:         exec.HostLaunch("git_remote_query"),
		Dir:            repoDir,
		Timeout:        remoteQueryTimeout,
		MaxOutputBytes: 64 << 10,
		AppendEnv: append([]string{
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_CONFIG_SYSTEM=/dev/null",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_TERMINAL_PROMPT=0",
			"GIT_PAGER=cat",
		}, toolchain...),
	})
	if err != nil || code != 0 {
		return nil, false
	}
	return out, true
}
