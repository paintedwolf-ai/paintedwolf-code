package command

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/tools"
)

func agentCommandLaunch(tctx tools.ToolContext, subject string, confinement *confine.Confinement, lease *confine.ActionLease, commandLine string) lycexec.LaunchPlan {
	launch := lycexec.AgentLaunch(lycexec.LaunchAgentCommand, subject, confinement)
	launch.ActionLease = lease
	if confinement == nil && strings.TrimSpace(tctx.Host.SessionScratchDir) != "" {
		scratch := strings.TrimSpace(tctx.Host.SessionScratchDir)
		if c := fspath.CanonicalPath(scratch); c != "" {
			scratch = c
		}
		launch = launch.WithExtraEnv(lycexec.ScratchEnv(scratch)...)
	}
	launch.CurrentAuthority = tools.AgentLaunchAuthority(tctx, confinement, lease, commandEgressIdentity(tctx, subject, commandLine))
	launch.RecordStart = tctx.Source.RecordViewProcess
	if tctx.Files.PackageExecution != nil {
		launch = launch.WithReducedEnvironment().WithExtraEnv(packageExecutionCacheEnv(tctx.Files.PackageExecution.CacheEnvironment)...)
	}
	if confinement != nil && confinement.CredentialStore.Granted {
		launch = launch.WithExtraEnv(credentialStoreSessionEnv()...)
	}
	return launch
}

func credentialStoreSessionEnv() []string {
	var out []string
	for _, key := range []string{"DBUS_SESSION_BUS_ADDRESS", "XDG_RUNTIME_DIR"} {
		if val, ok := os.LookupEnv(key); ok && val != "" {
			out = append(out, key+"="+val)
		}
	}
	return out
}

// packageExecutionCacheEnv points each declared cache variable below the
// cache convention, which is a default write root.
func packageExecutionCacheEnv(declared map[string]string) []string {
	cacheBase := os.Getenv("XDG_CACHE_HOME")
	if cacheBase == "" {
		home, _ := os.UserHomeDir()
		if home == "" {
			return nil
		}
		cacheBase = filepath.Join(home, ".cache")
	}
	out := make([]string, 0, len(declared))
	for name, dir := range declared {
		out = append(out, name+"="+filepath.Join(cacheBase, dir))
	}
	slices.Sort(out)
	return out
}
