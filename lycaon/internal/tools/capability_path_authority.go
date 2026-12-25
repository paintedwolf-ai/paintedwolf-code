package tools

import (
	"slices"

	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/policycode"

	"github.com/lycaon/lycaon/internal/confine"

	"github.com/lycaon/lycaon/internal/toolrejection"
)

// ValidateCapabilityPathAuthority uses the same session boundary as execution.
func ValidateCapabilityPathAuthority(args map[string]any, scratch, output string) *toolrejection.ToolReject {
	request, reject := capabilityrequest.ParseCapabilityRequest(args)
	if reject != nil || request == nil {
		return reject
	}
	for _, path := range request.ReadPaths {
		if confine.ControlPlanePathDenied(path, false, scratch, output) {
			scope := confine.ControlPlaneAccessScope{SessionScratch: scratch, SessionOutput: output}
			if _, err := confine.CaptureControlPlaneAccess(path, confine.AccessRead, scope); err == nil {
				continue
			}
			return &toolrejection.ToolReject{Code: policycode.SandboxControlPlaneDenied, Data: map[string]any{"path": path, "capability": "read_path"}}
		}
	}
	for _, root := range request.WriteRoots {
		if confine.ControlPlaneWriteRootDenied(root, scratch) {
			scope := confine.ControlPlaneAccessScope{SessionScratch: scratch, SessionOutput: output}
			if !slices.Contains(request.DirectoryWriteRoots, root) {
				if binding, err := confine.CaptureControlPlaneAccess(root, confine.AccessWrite, scope); err == nil && binding.ReviewComplete() {
					continue
				}
			}
			return &toolrejection.ToolReject{Code: policycode.SandboxControlPlaneDenied, Data: map[string]any{"path": root, "capability": "write_root"}}
		}
	}
	return nil
}
