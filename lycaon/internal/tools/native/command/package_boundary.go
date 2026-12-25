package command

import (
	"os"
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
	if execution := tctx.Files.PackageExecution; execution != nil {
		launch = launch.WithExtraEnv(execution.Environment...)
	}
	launch.CurrentAuthority = tools.AgentLaunchAuthority(tctx, confinement, lease, commandEgressIdentity(tctx, subject, commandLine))
	launch.RecordStart = tctx.Source.RecordViewProcess
	if confinement != nil && confinement.CredentialStore {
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
