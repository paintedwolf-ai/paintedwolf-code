package tools

import (
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// HostWriteRoot prefers a worker's isolated branch.
func HostWriteRoot(tctx ToolContext) string {
	if branch := strings.TrimSpace(tctx.Source.WorkerBranchRoot); branch != "" {
		return branch
	}
	return strings.TrimSpace(tctx.ActiveRootPath())
}

// ProjectWriteRoot is HostWriteRoot, or empty while Git works in a repository
// outside the attached folders.
func ProjectWriteRoot(tctx ToolContext) string {
	if strings.TrimSpace(tctx.Source.WorkerBranchRoot) == "" {
		if active, err := projectroot.ActiveRoot(tctx.Source.Roots, tctx.Source.ActiveRootID); err == nil && active.External {
			return ""
		}
	}
	return HostWriteRoot(tctx)
}

// ConfineRootsForAction shares write authority between policy and confinement.
func ConfineRootsForAction(tctx ToolContext) []string {
	if tctx.Source.ReadOnly {
		// The host supplies the owned workspace separately from project write roots.
		return nil
	}
	if branch := strings.TrimSpace(tctx.Source.WorkerBranchRoot); branch != "" {
		return workerBranchRoots(branch, tctx.Source.Roots)
	}
	out := make([]string, 0, len(tctx.Source.Roots)+1)
	if s := ProjectWriteRoot(tctx); s != "" {
		out = append(out, s)
	}
	for _, r := range tctx.Source.Roots {
		if s := strings.TrimSpace(r.Path); s != "" && !r.External {
			out = append(out, s)
		}
	}
	return out
}

// workerBranchRoots lists the project roots inside a branch. One root fills the
// branch; several each own a directory, and nothing may be written beside them.
func workerBranchRoots(branch string, sources []projectroot.RootRef) []string {
	if roots, err := projectroot.BranchRootPaths(branch, sources); err == nil {
		return roots
	}
	out := make([]string, 0, len(sources))
	for _, source := range sources {
		if dir, err := projectroot.BranchDirForID(source.ID); err == nil {
			out = append(out, filepath.Join(branch, dir))
		}
	}
	if len(out) == 0 {
		return []string{branch}
	}
	return out
}

// ConfineReadRootsForAction returns host-managed read allow-backs. A worker
// branch may sit below a denied primary ancestor, so its exact branch is added.
func ConfineReadRootsForAction(tctx ToolContext) []string {
	out := append([]string(nil), tctx.Files.ReadRoots...)
	if branch := strings.TrimSpace(tctx.Source.WorkerBranchRoot); branch != "" {
		out = append(out, branch)
	}
	return UniqueRoots(out)
}

// ValidateAttachedRootsForAction converts an attached-lane boundary refusal
// into a structured tool reject.
func ValidateAttachedRootsForAction(roots []string) *toolrejection.ToolReject {
	return writeRootRefusalReject(confine.ValidateAttachedWriteRoots(roots))
}

// ValidateGrantedRootsForAction converts a granted-lane boundary refusal into
// a structured tool reject.
func ValidateGrantedRootsForAction(roots []string, sessionScratch string) *toolrejection.ToolReject {
	return writeRootRefusalReject(confine.ValidateGrantedWriteRoots(roots, sessionScratch))
}

// writeRootRefusalReject publishes refusals under the registered guidance code;
// the confine lane code rides along as the machine reason.
func writeRootRefusalReject(err *confine.WriteRootRefusalError) *toolrejection.ToolReject {
	if err == nil {
		return nil
	}
	code := policycode.SandboxCapabilityRequestInvalid
	if err.Code == confine.WriteRootCodeControlPlane || err.Code == confine.WriteRootCodeContainsState {
		code = policycode.SandboxControlPlaneDenied
	}
	return &toolrejection.ToolReject{
		Code: code,
		Data: map[string]any{
			"path":   filepath.ToSlash(err.Path),
			"reason": err.Code,
		},
	}
}
