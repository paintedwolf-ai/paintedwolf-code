package gitexec

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/exec"
)

// ConfigValue is one setting; a key written without a value has no Text and
// is not Set.
type ConfigValue struct {
	Text string
	Set  bool
}

// ReadUserSettings returns the settings that hold in repoDir, the repository's
// over the person's own. Section and variable names are in lower case.
func ReadUserSettings(ctx context.Context, repoDir string) (map[string]ConfigValue, error) {
	bin, err := productionExecution().binaryPath()
	if err != nil {
		return nil, err
	}
	toolchain, err := toolchainEnv(bin)
	if err != nil {
		return nil, err
	}
	out, code, err := exec.Run(ctx, bin, []string{"config", "--list", "--null"}, exec.ExecOpts{
		Launch:    exec.HostLaunch("git_config_query"),
		Dir:       repoDir,
		Timeout:   hostConfigQueryTimeout,
		AppendEnv: userConfigEnv(toolchain),
	})
	if err != nil {
		return nil, fmt.Errorf("read the Git settings: %w", err)
	}
	if code != 0 {
		return nil, fmt.Errorf("read the Git settings: %s", strings.TrimSpace(string(out)))
	}
	settings := map[string]ConfigValue{}
	for entry := range strings.SplitSeq(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		key, value, set := strings.Cut(entry, "\n")
		settings[key] = ConfigValue{Text: value, Set: set}
	}
	return settings, nil
}

// userConfigEnv lets Git read the person's own configuration, without a
// system file.
func userConfigEnv(toolchain []string) []string {
	globalPath := userGlobalGitConfigPath()
	if globalPath == "" {
		globalPath = "/dev/null"
	}
	return append([]string{
		"GIT_CONFIG_GLOBAL=" + globalPath,
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_PAGER=cat",
	}, toolchain...)
}
