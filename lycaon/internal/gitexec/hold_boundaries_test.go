package gitexec

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestHashIdentityConfigFileBoundary(t *testing.T) {
	dir := t.TempDir()

	// Positive: empty, /dev/null, absent, and clean local config file succeed.
	for _, p := range []string{"", "/dev/null", filepath.Join(dir, "missing")} {
		if !hashIdentityConfigFile(sha256.New(), p) {
			t.Fatalf("hashIdentityConfigFile(%q) = false, want true", p)
		}
	}
	safeCfg := filepath.Join(dir, "safe.cfg")
	testutil.FailErr(t, "write safe cfg", os.WriteFile(safeCfg, []byte("[user]\n\tname = Test\n"), 0o644))
	if !hashIdentityConfigFile(sha256.New(), safeCfg) {
		t.Fatal("hashIdentityConfigFile(safe) = false, want true")
	}

	// Negative: include directive or unreadable directory refuses cache key.
	incCfg := filepath.Join(dir, "include.cfg")
	testutil.FailErr(t, "write include cfg", os.WriteFile(incCfg, []byte("[include]\n\tpath = /etc/gitconfig\n"), 0o644))
	if hashIdentityConfigFile(sha256.New(), incCfg) {
		t.Fatal("hashIdentityConfigFile accepted config with include directive")
	}
	if hashIdentityConfigFile(sha256.New(), dir) {
		t.Fatal("hashIdentityConfigFile accepted directory path")
	}
}

func TestRepoAuditCacheKeyBoundary(t *testing.T) {
	// Negative: unresolved repo returns empty key and forces audit.
	if key, needs := repoAuditCacheKey(gitrepo.Repo{}); key != "" || !needs {
		t.Fatalf("unresolved repo = (%q, %v), want (\"\", true)", key, needs)
	}

	root := t.TempDir()
	gitDir := filepath.Join(root, ".git")
	testutil.FailErr(t, "mkdir .git", os.MkdirAll(gitDir, 0o755))
	repo := gitrepo.Repo{Root: root, GitDir: gitDir, CommonDir: gitDir}

	// Positive: clean config yields cache key with needsAudit=false.
	cfgPath := filepath.Join(gitDir, "config")
	testutil.FailErr(t, "write safe config", os.WriteFile(cfgPath, []byte("[core]\n\tbare = false\n"), 0o644))
	key, needs := repoAuditCacheKey(repo)
	if key == "" || needs {
		t.Fatalf("safe config = (%q, %v), want (non-empty, false)", key, needs)
	}

	// Positive detection: unsafe key marks needsAudit=true.
	testutil.FailErr(t, "write gitProxy config", os.WriteFile(cfgPath, []byte("[core]\n\tgitProxy = /tmp/evil\n"), 0o644))
	key, needs = repoAuditCacheKey(repo)
	if key == "" || !needs {
		t.Fatalf("unsafe config = (%q, %v), want (non-empty, true)", key, needs)
	}

	// Negative: include directive refuses caching and forces audit.
	testutil.FailErr(t, "write include config", os.WriteFile(cfgPath, []byte("[includeIf \"gitdir:/\"]\n\tpath = /tmp/other\n"), 0o644))
	if key, needs := repoAuditCacheKey(repo); key != "" || !needs {
		t.Fatalf("include config = (%q, %v), want (\"\", true)", key, needs)
	}
}
