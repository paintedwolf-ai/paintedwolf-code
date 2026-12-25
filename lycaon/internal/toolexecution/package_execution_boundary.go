package toolexecution

import (
	"context"
	"fmt"
	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/exec"

	"github.com/lycaon/lycaon/internal/packageexec"
	"github.com/lycaon/lycaon/internal/registrysettings"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func (e *Boundary) preflightPackageExecution(
	ctx context.Context,
	tool, profileID string,
	args map[string]any,
	tc *tools.ToolContext,
) error {
	request, reject := capabilityrequest.ParseCapabilityRequest(args)
	if reject != nil {
		return reject
	}
	if request != nil && request.HostExecution {
		tc.Files.PackageExecution = nil
		return nil
	}
	if tc.Invocation.Contract.Supports(toolcontract.CapabilityHeldTerminalInput) && e.packageExecution != nil {
		input, _ := args["input"].(string)
		if execution, matched := e.packageExecution.ClassifyTerminalInput(input); matched {
			return e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, &toolrejection.ToolReject{
				Code: policycode.RemotePackageExecutionRequiresFreshBoundary,
				Data: map[string]any{
					"manager": execution.Manager,
					"command": strings.TrimSpace(strings.ReplaceAll(input, "{Enter}", "")),
				},
			})
		}
	}
	if !tc.Invocation.Contract.Supports(toolcontract.CapabilityPackageExecution) {
		return nil
	}
	if e.packageExecutionErr != nil {
		return fmt.Errorf("package execution preflight unavailable: %w", e.packageExecutionErr)
	}
	if e.packageExecution == nil {
		return nil
	}
	folder := tc.ActiveRootPath()
	if cwd, _ := args["cwd"].(string); strings.TrimSpace(cwd) != "" {
		resolved, err := tools.ApprovalFolderVariablePath(*tc, cwd)
		if err != nil {
			return fmt.Errorf("package execution folder: %w", err)
		}
		folder = resolved
	}
	var packageExecution *packageexec.Execution
	var err error
	if tc.Invocation.NativeOperation != nil {
		stages := make([]exec.Stage, 0, len(tc.Invocation.NativeStages))
		for _, stage := range tc.Invocation.NativeStages {
			if len(stage.Argv) == 0 {
				return fmt.Errorf("native package preflight requires bound argv")
			}
			stages = append(stages, exec.Stage{Name: stage.Argv[0], Args: stage.Argv[1:], Canonical: stage.CommandLine})
		}
		packageExecution, err = e.packageExecution.PreflightStages(ctx, stages, folder, tc.ActiveRootPath())
	} else {
		packageExecution, err = e.packageExecution.Preflight(ctx, args, folder, tc.ActiveRootPath())
	}
	if err != nil {
		return fmt.Errorf("package execution preflight: %w", err)
	}
	if packageExecution != nil && packageExecution.RegistryRefusal != nil {
		refusal := packageExecution.RegistryRefusal
		return e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, &toolrejection.ToolReject{
			Code: policycode.RemotePackageRegistryNotSettled,
			Data: registryRefusalFacts(refusal, commandsurface.PrimaryCommandLine(args, nil)),
		})
	}
	tc.Files.PackageExecution = packageExecution
	return nil
}

func (e *Boundary) rejectPackageBoundaryWidening(
	ctx context.Context,
	tool, profileID string,
	args map[string]any,
	tc tools.ToolContext,
) error {
	if tc.Files.PackageExecution == nil {
		return nil
	}
	request, reject := capabilityrequest.ParseCapabilityRequest(args)
	if reject != nil {
		return e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, reject)
	}
	blocked := packageBoundaryWidening(request, tc.Local.SocksProxyEnv)
	if len(blocked) == 0 {
		return nil
	}
	return e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, &toolrejection.ToolReject{
		Code: policycode.RemotePackageExecutionCapabilityDenied,
		Data: map[string]any{
			"manager":      tc.Files.PackageExecution.Manager,
			"command":      commandsurface.PrimaryCommandLine(args, nil),
			"capabilities": blocked,
		},
	})
}

func packageBoundaryWidening(request *capabilityrequest.CapabilityRequest, socksProxy bool) []string {
	var blocked []string
	if socksProxy {
		blocked = append(blocked, "socks_proxy")
	}
	if request == nil {
		return blocked
	}
	if len(request.HostResources) > 0 {
		blocked = append(blocked, "host_resources")
	}
	if len(request.SocketPaths) > 0 {
		blocked = append(blocked, "socket_paths")
	}
	if request.DirectIP != nil {
		blocked = append(blocked, "direct_ip")
	}
	if request.LocalListen != nil {
		blocked = append(blocked, "local_listen")
	}
	if request.LoopbackConnect != nil {
		blocked = append(blocked, "loopback_connect")
	}
	if request.CredentialStore {
		blocked = append(blocked, "credential_store")
	}
	sort.Strings(blocked)
	return blocked
}

func registryRefusalFacts(refusal *packageexec.RegistryRefusal, command string) map[string]any {
	unreadable := refusal.Reason == packageexec.RegistryUnreadable
	problem := func(kind registrysettings.SettingsProblem) bool { return unreadable && refusal.Problem == kind }
	return map[string]any{
		"manager": refusal.Manager, "command": command, "registry_file": refusal.File,
		"registry_address": refusal.Address, "registry_flag": refusal.Flag,
		"registry_not_named":      refusal.Reason == packageexec.RegistryNotNamed,
		"registry_conflict":       refusal.Reason == packageexec.RegistryConflict,
		"registry_unsupported":    refusal.Reason == packageexec.RegistryUnsupported,
		"registry_wrapped":        refusal.Reason == packageexec.RegistryWrapped,
		"registry_source_unread":  refusal.Reason == packageexec.RegistryUnread,
		"registry_file_variable":  problem(registrysettings.ProblemVariable),
		"registry_file_address":   problem(registrysettings.ProblemAddress),
		"registry_file_several":   problem(registrysettings.ProblemSeveral),
		"registry_file_format":    problem(registrysettings.ProblemFormat),
		"registry_file_closed":    problem(registrysettings.ProblemAccess),
		"registry_file_no_reader": problem(registrysettings.ProblemNoReader),
	}
}
