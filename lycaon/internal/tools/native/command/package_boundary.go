package command

import (
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func agentCommandLaunch(tctx tools.ToolContext, subject string, confinement *confine.Confinement, lease *confine.ActionLease, commandLine string) lycexec.LaunchPlan {
	launch := tools.AgentCommandLaunch(tctx, subject, confinement, lease, commandEgressIdentity(tctx, subject, commandLine))
	launch.ActionLease = lease
	if confinement == nil && strings.TrimSpace(tctx.Host.SessionScratchDir) != "" {
		scratch := strings.TrimSpace(tctx.Host.SessionScratchDir)
		if c := fspath.CanonicalPath(scratch); c != "" {
			scratch = c
		}
		launch = launch.WithExtraEnv(lycexec.ScratchEnv(scratch)...)
	}
	if confinement != nil && confinement.CredentialStore {
		launch = launch.WithExtraEnv(credentialStoreSessionEnv()...)
	}
	return launch
}

// withFolderVariables names the call's folders in the environment of the
// programs it starts. Folder names never take a name that the launcher reserves.
func withFolderVariables(tctx tools.ToolContext, launch lycexec.LaunchPlan) lycexec.LaunchPlan {
	folders := projectpaths.FolderVariables(tctx)
	entries := make([]string, 0, len(folders))
	for _, name := range slices.Sorted(maps.Keys(folders)) {
		entries = append(entries, name+"="+folders[name])
	}
	return launch.WithExtraEnv(entries...)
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
