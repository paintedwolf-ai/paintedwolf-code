package gitexec

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/policycode"
)

const repoConfigAuditTimeout = 10 * time.Second

// UnsafeRepoConfigError reports executable repository configuration.
type UnsafeRepoConfigError struct {
	Keys []string
}

func (e *UnsafeRepoConfigError) Error() string {
	return "gitexec: repository config declares commands this host will not run: " + strings.Join(e.Keys, ", ")
}

// Code returns the structured reject code for tool/API mapping.
func (e *UnsafeRepoConfigError) Code() policycode.Code { return policycode.GitRepoConfigUnsafe }

// KeyList renders the offending keys for notice copy.
func (e *UnsafeRepoConfigError) KeyList() string { return strings.Join(e.Keys, ", ") }

// lfsFilterName identifies the host-defined filter.
const lfsFilterName = "lfs"

// refusedFixedKeys have no inert value or disabling flag.
var refusedFixedKeys = []string{"core.gitProxy"}

// executableSubsectionFamily describes an open-named command family.
type executableSubsectionFamily struct {
	Section     string
	Variables   []string
	HostDefined string
}

// Only families without a disabling flag belong here.
var executableSubsectionFamilies = []executableSubsectionFamily{
	{
		// Filters run during staging and checkout.
		Section:     "filter",
		Variables:   []string{"clean", "smudge", "process"},
		HostDefined: lfsFilterName,
	},
	{
		// Merge drivers have no disabling flag.
		Section:   "merge",
		Variables: []string{"driver"},
	},
	{
		// git-lfs runs custom transfer agents and extension programs during
		// the host's own LFS filter.
		Section:   "lfs",
		Variables: []string{"path", "clean", "smudge"},
	},
	{
		// Trailer commands execute arbitrary shell commands during commit/interpret-trailers.
		Section:   "trailer",
		Variables: []string{"cmd"},
	},
}

// auditRepoConfig rejects executable settings from the discovered or explicitly targeted repository.
func (e execution) auditRepoConfig(ctx context.Context, dir string, opts Opts) error {
	var configFiles []string
	var auditEnv []string
	if opts.GitDir != "" || opts.CommonDir != "" {
		commonDir := opts.CommonDir
		if commonDir == "" {
			commonDir = opts.GitDir
		}
		if commonDir != "" {
			configFiles = append(configFiles, filepath.Join(commonDir, "config"))
		}
		if opts.GitDir != "" {
			configFiles = append(configFiles, filepath.Join(opts.GitDir, "config.worktree"))
			auditEnv = append(auditEnv, "GIT_DIR="+opts.GitDir)
		}
		if opts.CommonDir != "" {
			auditEnv = append(auditEnv, "GIT_COMMON_DIR="+opts.CommonDir)
		}
	} else {
		repo, err := gitrepo.Discover(dir)
		if errors.Is(err, gitrepo.ErrNotRepository) {
			return nil
		}
		configFiles = repo.LocalConfigFiles()
	}
	cacheKey, needsAudit := repoAuditCacheKeyForFiles(configFiles)
	if cacheKey != "" {
		if cached, hit := repoAuditCache.Load(cacheKey); hit {
			return unsafeRepoConfigResult(cached)
		}
		if !needsAudit {
			var clean []string
			repoAuditCache.Store(cacheKey, clean)
			return nil
		}
	}
	keys, err := e.unsafeRepoConfigKeys(ctx, dir, auditEnv)
	if err != nil {
		// Failed audits are not cached.
		return err
	}
	if cacheKey != "" {
		repoAuditCache.Store(cacheKey, keys)
	}
	return unsafeRepoConfigResult(keys)
}

var repoAuditCache sync.Map // string -> []string

func unsafeRepoConfigResult(v any) error {
	keys, _ := v.([]string)
	if len(keys) == 0 {
		return nil
	}
	return &UnsafeRepoConfigError{Keys: keys}
}

// Content and absence are part of the audit cache identity.
func repoAuditCacheKey(repo gitrepo.Repo) (string, bool) {
	return repoAuditCacheKeyForFiles(repo.LocalConfigFiles())
}

func repoAuditCacheKeyForFiles(files []string) (string, bool) {
	if len(files) == 0 {
		// Unresolved layouts are audited on every call.
		return "", true
	}
	sum := sha256.New()
	needsAudit := false
	for i, path := range files {
		sum.Write([]byte{0})
		sum.Write([]byte(strconv.Itoa(i)))
		sum.Write([]byte{0})
		raw, err := gitrepo.File(path).Read(gitrepo.MaxConfigBytes)
		switch {
		case err == nil:
			if strings.Contains(strings.ToLower(string(raw)), "include") {
				return "", true
			}
			sum.Write([]byte(strconv.Itoa(len(raw))))
			sum.Write([]byte{0})
			sum.Write(raw)
			if !needsAudit && mayContainUnsafeRepoConfig(raw) {
				needsAudit = true
			}
		case errors.Is(err, fs.ErrNotExist):
			sum.Write([]byte("absent"))
		default:
			return "", true // unreadable input: no honest key
		}
	}
	return hex.EncodeToString(sum.Sum(nil)), needsAudit
}

// mayContainUnsafeRepoConfig is false only when the audit cannot refuse raw: every key the audit
// refuses spells its section and variable names in the file, as config text never escapes them.
func mayContainUnsafeRepoConfig(raw []byte) bool {
	lower := strings.ToLower(string(raw))
	for _, key := range refusedFixedKeys {
		section, variable, _ := strings.Cut(strings.ToLower(key), ".")
		if strings.Contains(lower, section) && strings.Contains(lower, variable) {
			return true
		}
	}
	for _, family := range executableSubsectionFamilies {
		if !strings.Contains(lower, strings.ToLower(family.Section)) {
			continue
		}
		for _, variable := range family.Variables {
			if strings.Contains(lower, strings.ToLower(variable)) {
				return true
			}
		}
	}
	return false
}

// unsafeRepoConfigKeys reads repository-local key names.
func (e execution) unsafeRepoConfigKeys(ctx context.Context, dir string, extraEnv []string) ([]string, error) {
	bin, err := e.binaryPath()
	if err != nil {
		return nil, err
	}
	toolchain, err := toolchainEnv(bin)
	if err != nil {
		return nil, err
	}
	auditCtx, cancel := context.WithTimeout(ctx, repoConfigAuditTimeout)
	defer cancel()

	env := append(queryEnv(), toolchain...)
	env = append(env, extraEnv...)
	out, code, err := exec.Run(auditCtx, bin, repoConfigAuditArgv(), exec.ExecOpts{
		Launch:         exec.HostLaunch("git_repo_config_audit"),
		Dir:            dir,
		Timeout:        repoConfigAuditTimeout,
		MaxOutputBytes: 4 << 20,
		AppendEnv:      env,
	})
	if err != nil {
		return nil, err
	}
	// Exit 1 with no output means no local configuration.
	if code != 0 && len(strings.TrimSpace(string(out))) > 0 {
		return nil, fmt.Errorf("gitexec: read repository config: exit %d", code)
	}
	return classifyRepoConfigKeys(out), nil
}

// repoConfigAuditArgv constructs the local configuration query. Every Git
// invocation follows include directives, so the audit does too.
func repoConfigAuditArgv() []string {
	return []string{"config", "--local", "--includes", "--list", "--name-only", "--null"}
}

func classifyRepoConfigKeys(out []byte) []string {
	found := map[string]bool{}
	for _, raw := range strings.Split(string(out), "\x00") {
		key := strings.TrimSpace(raw)
		if key == "" {
			continue
		}
		if fixed, ok := refusedFixedKey(key); ok {
			found[fixed] = true
			continue
		}
		if name, family, ok := executableSubsectionName(key); ok {
			found[family.Section+"."+name] = true
		}
	}
	if len(found) == 0 {
		return nil
	}
	keys := make([]string, 0, len(found))
	for k := range found {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// refusedFixedKey returns the canonical spelling of a refused key.
func refusedFixedKey(key string) (string, bool) {
	for _, want := range refusedFixedKeys {
		if strings.EqualFold(key, want) {
			return want, true
		}
	}
	return "", false
}

// Subsections are case-sensitive; sections and variables are not.
func executableSubsectionName(key string) (string, executableSubsectionFamily, bool) {
	for _, family := range executableSubsectionFamilies {
		prefix := family.Section + "."
		if len(key) <= len(prefix) || !strings.EqualFold(key[:len(prefix)], prefix) {
			continue
		}
		rest := key[len(prefix):]
		dot := strings.LastIndex(rest, ".")
		if dot <= 0 {
			continue
		}
		if !containsFold(family.Variables, rest[dot+1:]) {
			continue
		}
		name := rest[:dot]
		if name == "" || (family.HostDefined != "" && name == family.HostDefined) {
			continue
		}
		return name, family, true
	}
	return "", executableSubsectionFamily{}, false
}

func containsFold(values []string, want string) bool {
	for _, v := range values {
		if strings.EqualFold(v, want) {
			return true
		}
	}
	return false
}
