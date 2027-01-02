package gitexec

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/gitengine"
)

// queryEnv isolates Git configuration and suppresses interactive prompts.
func queryEnv() []string {
	return []string{
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_PAGER=cat",
	}
}

func noAskpassEnv() []string {
	return append(queryEnv(), "GIT_ASKPASS=", "SSH_ASKPASS=")
}

// buildEnv returns final environment overrides.
func (e execution) buildEnv(ctx context.Context, bin string, opts Opts, includeSigningAgent bool) ([]string, error) {
	hooksDir, err := e.emptyHooksDir()
	if err != nil {
		return nil, err
	}
	layout, err := gitengine.PinnedLayout()
	if err != nil {
		return nil, err
	}
	extras := append(noAskpassEnv(),
		"GIT_FLUSH=1",
		"GIT_OPTIONAL_LOCKS=0",
		// Reuse the empty hooks directory as an empty template source.
		"GIT_TEMPLATE_DIR="+hooksDir,
	)
	if opts.IndexFile != "" {
		if !filepath.IsAbs(opts.IndexFile) || strings.ContainsRune(opts.IndexFile, 0) {
			return nil, fmt.Errorf("scratch index must be an absolute path")
		}
		extras = append(extras, "GIT_INDEX_FILE="+opts.IndexFile)
	}
	for _, pair := range []struct {
		env, val, label string
	}{
		{"GIT_DIR", opts.GitDir, "git dir"},
		{"GIT_COMMON_DIR", opts.CommonDir, "common dir"},
		{"GIT_WORK_TREE", opts.WorkTree, "work tree"},
		{"GIT_OBJECT_DIRECTORY", opts.ObjectDir, "object dir"},
	} {
		if pair.val == "" {
			continue
		}
		if !filepath.IsAbs(pair.val) || strings.ContainsRune(pair.val, 0) {
			return nil, fmt.Errorf("gitexec: %s must be an absolute path", pair.label)
		}
		extras = append(extras, pair.env+"="+pair.val)
	}
	if len(opts.AlternateObjectDirs) > 0 {
		for _, dir := range opts.AlternateObjectDirs {
			if !filepath.IsAbs(dir) || strings.ContainsRune(dir, 0) || strings.ContainsRune(dir, os.PathListSeparator) {
				return nil, fmt.Errorf("gitexec: alternate object dir must be a valid absolute path")
			}
		}
		extras = append(extras, "GIT_ALTERNATE_OBJECT_DIRECTORIES="+strings.Join(opts.AlternateObjectDirs, string(os.PathListSeparator)))
	}
	if opts.DisableGrafts {
		extras = append(extras, "GIT_GRAFT_FILE="+os.DevNull)
	}
	if opts.NoReplaceObjects {
		extras = append(extras, "GIT_NO_REPLACE_OBJECTS=1")
	}
	if opts.ReflogAction != "" {
		extras = append(extras, "GIT_REFLOG_ACTION="+opts.ReflogAction)
	}
	if opts.Offline {
		// Git reads a set but empty allow list as "no protocol", ahead of any protocol.*.allow.
		extras = append(extras, "GIT_ALLOW_PROTOCOL=")
	}
	if opts.EnglishMessages {
		extras = append(extras, "LC_ALL=C")
	}
	extras = append(extras, toolchainEnvFor(bin, layout, exec.EffectivePathValue())...)
	trust, err := hostTrustEnv(layout, opts.Profile)
	if err != nil {
		return nil, err
	}
	extras = append(extras, trust...)
	// Host bookkeeping in an agent's call never fetches LFS content.
	if hostPurposeInAgentEntry(ctx) {
		extras = append(extras, "GIT_LFS_SKIP_SMUDGE=1")
	}
	if (opts.Profile == ProfileNetwork || includeSigningAgent) && !agentLaunched(ctx) {
		if socket := e.agentSocket(ctx); socket != "" {
			extras = append(extras, "SSH_AUTH_SOCK="+socket)
		}
	}
	if opts.Identity != nil {
		name := strings.TrimSpace(opts.Identity.Name)
		email := strings.TrimSpace(opts.Identity.Email)
		if name == "" || email == "" {
			return nil, fmt.Errorf("gitexec: Identity requires Name and Email")
		}
		extras = append(extras,
			"GIT_AUTHOR_NAME="+name,
			"GIT_AUTHOR_EMAIL="+email,
			"GIT_COMMITTER_NAME="+name,
			"GIT_COMMITTER_EMAIL="+email,
		)
		if !opts.Identity.Timestamp.IsZero() {
			when := opts.Identity.Timestamp.UTC().Format(time.RFC3339)
			extras = append(extras, "GIT_AUTHOR_DATE="+when, "GIT_COMMITTER_DATE="+when)
		}
	}
	return extras, nil
}

// toolchainEnv points Git at the pinned toolchain's helper programs.
func toolchainEnv(bin string) ([]string, error) {
	layout, err := gitengine.PinnedLayout()
	if err != nil {
		return nil, err
	}
	return toolchainEnvFor(bin, layout, exec.EffectivePathValue()), nil
}

func toolchainEnvFor(bin string, layout gitengine.Layout, pathValue string) []string {
	root := layout.Root(bin)
	env := []string{"GIT_EXEC_PATH=" + filepath.Join(root, filepath.FromSlash(layout.ExecPath))}
	if len(layout.RuntimePath) == 0 {
		return env
	}
	dirs := make([]string, 0, len(layout.RuntimePath)+1)
	for _, dir := range layout.RuntimePath {
		dirs = append(dirs, filepath.Join(root, filepath.FromSlash(dir)))
	}
	return append(env, "PATH="+strings.Join(append(dirs, pathValue), string(filepath.ListSeparator)))
}

// hostTrustEnv points a toolchain that carries no trust store, and whose TLS
// library has no usable default, at the host's CA bundle. Only a network
// invocation fails without one.
func hostTrustEnv(layout gitengine.Layout, profile Profile) ([]string, error) {
	return hostTrustEnvFrom(layout.HostCABundle, profile, hostCABundles)
}

func hostTrustEnvFrom(needed bool, profile Profile, candidates []string) ([]string, error) {
	if !needed {
		return nil, nil
	}
	if bundle, ok := firstReadableFile(candidates); ok {
		return []string{"GIT_SSL_CAINFO=" + bundle}, nil
	}
	if profile == ProfileNetwork {
		return nil, &CABundleUnavailableError{Searched: slices.Clone(candidates)}
	}
	return nil, nil
}

// hostCABundles is crypto/x509's Linux certificate file search order.
var hostCABundles = []string{
	"/etc/ssl/certs/ca-certificates.crt",
	"/etc/pki/tls/certs/ca-bundle.crt",
	"/etc/ssl/ca-bundle.pem",
	"/etc/pki/tls/cacert.pem",
	"/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem",
	"/etc/ssl/cert.pem",
}

func firstReadableFile(candidates []string) (string, bool) {
	for _, path := range candidates {
		file, err := os.Open(path)
		if err != nil {
			continue
		}
		info, err := file.Stat()
		_ = file.Close()
		if err == nil && info.Mode().IsRegular() {
			return path, true
		}
	}
	return "", false
}

// CABundleUnavailableError reports that no host trust store is readable, so
// the bundled Git cannot verify TLS peers.
type CABundleUnavailableError struct {
	Searched []string
}

func (e *CABundleUnavailableError) Error() string {
	return "gitexec: no readable CA certificate bundle for HTTPS remotes (searched " + strings.Join(e.Searched, ", ") + "); install the distribution's CA certificates package"
}
