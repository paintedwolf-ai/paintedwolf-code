package exec

import "testing"

func TestIsLauncherOwnedEnvKey(t *testing.T) {
	reserved := []string{
		"ENV", "env",
		"BASH_ENV", "bash_env",
		"NODE_OPTIONS", "node_options",
		"PERL5OPT", "RUBYOPT", "SSLKEYLOGFILE",
		"PATH", "path",
		"LD_PRELOAD", "ld_cache",
		"DYLD_LIBRARY_PATH", "dyld_insert_libraries",
		"GIT_DIR", "git_tools",
		"LYCAON_TOKEN", "lycaon_foo",
		"HOME", "home",
		"USER", "LOGNAME",
		"TMPDIR", "tmpdir", "TMP", "TEMP",
		"XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME",
		"LANG", "LANGUAGE", "NO_COLOR", "LC_ALL", "lc_ctype",
		"TERM", "PAGER", "SCRATCH_DIR", "scratch_dir",
	}
	for _, key := range reserved {
		if !IsLauncherOwnedEnvKey(key) {
			t.Errorf("IsLauncherOwnedEnvKey(%q) = false, want true", key)
		}
	}

	allowed := []string{
		"api", "grafana_dash", "payments_api", "_2026_site",
		"build", "docs", "target", "prefix",
		"folder_env", "folder_path", "folder_git_tools", "folder_ld_cache",
		"folder_scratch", "folder_http_proxy",
	}
	for _, key := range allowed {
		if IsLauncherOwnedEnvKey(key) {
			t.Errorf("IsLauncherOwnedEnvKey(%q) = true, want false", key)
		}
		if err := ValidateInlineEnv(map[string]string{key: "/tmp/example"}); err != nil {
			t.Errorf("ValidateInlineEnv(%q) unexpected error: %v", key, err)
		}
	}
}
