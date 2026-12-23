package projectpaths

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythoncatalog"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// PythonBoundTarget carries the four distinct values bound once at the tool
// boundary for a cwd or script field: submitted operand, logical guest path,
// canonical document target, and backing entry identity for revalidation.
type PythonBoundTarget struct {
	Submitted       string
	GuestPath       string
	RootID          string
	Branch          string
	RelPath         string
	BackingDir      string
	BackingIdentity string
	EntryKind       PythonMountKind
	IsDir           bool
}

// PythonBoundInvocation preserves the bound cwd and optional script identity
// captured before approval pause so execution revalidates the exact reviewed
// targets without silently running a replaced file or switched branch.
type PythonBoundInvocation struct {
	CWD       PythonBoundTarget
	HasCWD    bool
	Script    PythonBoundTarget
	HasScript bool
}

// ValidatePythonToolArgs validates direct python tool arguments, refusing them as invalid tool
// arguments.
func ValidatePythonToolArgs(args map[string]any) (pythoncatalog.DirectToolRequest, error) {
	validated, err := pythoncatalog.ValidateDirectToolArgs(args)
	if err != nil {
		return pythoncatalog.DirectToolRequest{}, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{"reason": err.Error(), "tool": "python"})
	}
	return validated, nil
}

// PythonRequiresCWDBinding reports whether req must bind a workspace working directory. Only a
// manifest-served module without an explicit cwd runs without an admitted folder.
func PythonRequiresCWDBinding(req pythoncatalog.DirectToolRequest) bool {
	return req.Cwd != "" || !req.RunsFromManifest()
}

// BindPythonApproval binds the cwd and script that approval presents for req and execution
// later revalidates.
func BindPythonApproval(ctx context.Context, tc tools.ToolContext, req pythoncatalog.DirectToolRequest) (PythonBoundInvocation, error) {
	var bound PythonBoundInvocation
	if !PythonRequiresCWDBinding(req) {
		return bound, nil
	}
	layout := BuildPythonLayout(tc, tc.Source.ReadOnly || tc.Source.AskMode)
	cwd, err := BindPythonCWD(ctx, tc, layout, req.Cwd)
	if err != nil {
		return PythonBoundInvocation{}, err
	}
	bound.CWD, bound.HasCWD = cwd, true
	if req.Script != "" {
		script, err := BindPythonScript(ctx, tc, layout, cwd, req.Script)
		if err != nil {
			return PythonBoundInvocation{}, err
		}
		bound.Script, bound.HasScript = script, true
	}
	return bound, nil
}

// BindPythonCWD validates and binds a Python cwd field against layout.
func BindPythonCWD(ctx context.Context, tc tools.ToolContext, layout PythonLayout, rawCWD string) (PythonBoundTarget, error) {
	if reject := tools.ValidateRootsCurrent(tc); reject != nil {
		return PythonBoundTarget{}, reject
	}
	if err := tools.ValidateWorkerBranch(ctx, tc); err != nil {
		return PythonBoundTarget{}, err
	}

	if rawCWD == "" || rawCWD == "." || rawCWD == "./" {
		if layout.DefaultEntry == nil {
			return PythonBoundTarget{}, &toolrejection.ToolReject{
				Code: policycode.CwdOutOfScope,
				Data: map[string]any{"cwd": rawCWD, "tool": "python"},
			}
		}
		return validatePythonDirTarget(rawCWD, *layout.DefaultEntry, "")
	}

	entry, rel, reason, err := resolvePythonField(tc, layout, nil, rawCWD, false)
	if err != nil {
		return PythonBoundTarget{}, err
	}
	if reason != "" {
		return PythonBoundTarget{}, &toolrejection.ToolReject{
			Code: policycode.CwdOutOfScope,
			Data: map[string]any{"cwd": rawCWD, "tool": "python"},
		}
	}
	return validatePythonDirTarget(rawCWD, entry, rel)
}

// BindPythonScript validates and binds a Python script field relative to an
// already-bound cwd using metadata-only confined resolution (never reading
// script bytes).
func BindPythonScript(ctx context.Context, tc tools.ToolContext, layout PythonLayout, boundCWD PythonBoundTarget, rawScript string) (PythonBoundTarget, error) {
	if reject := tools.ValidateRootsCurrent(tc); reject != nil {
		return PythonBoundTarget{}, reject
	}
	if err := tools.ValidateWorkerBranch(ctx, tc); err != nil {
		return PythonBoundTarget{}, err
	}
	if rawScript == "" {
		return PythonBoundTarget{}, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{"reason": "script must not be empty", "tool": "python"})
	}

	entry, rel, reason, err := resolvePythonField(tc, layout, &boundCWD, rawScript, true)
	if err != nil {
		return PythonBoundTarget{}, err
	}
	if reason != "" {
		return PythonBoundTarget{}, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
			"reason": "This script path is unavailable in the Python view. Use a host file operation.",
			"tool":   "python",
		})
	}
	guestPath := joinGuestPosix(entry.LogicalDir, rel)
	backingID, mode, probeErr := probeConfinedEntryIdentity(entry, rel)
	if probeErr != nil {
		// Only fall back to unsaved editor metadata when the backing file is
		// genuinely absent on disk (never masking confinement or access errors).
		hasDraft := false
		if errors.Is(probeErr, fs.ErrNotExist) && tc.Source.EditorDocuments != nil && entry.Kind == PythonMountProject {
			if branch, berr := tc.SourceBranch(entry.RootID); berr == nil {
				_ = tc.Source.EditorDocuments.VisitUnsavedDocuments(ctx, tc.Identity.ProjectID, branch, entry.RootID, rel, false, func(st tools.EditorDocumentState) error {
					if st.RootID == entry.RootID && st.Path == rel && st.ID != "" {
						hasDraft = true
						backingID = "editor:" + st.ID + ":" + strconv.FormatInt(st.Revision, 10)
					}
					return nil
				})
			}
		}
		if !hasDraft {
			return PythonBoundTarget{}, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
				"reason": "script path does not exist in admitted Python view: " + rawScript,
				"tool":   "python",
			})
		}
	} else if !mode.IsRegular() {
		return PythonBoundTarget{}, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
			"reason": "script path is not a regular file: " + rawScript,
			"tool":   "python",
		})
	}
	return PythonBoundTarget{
		Submitted:       rawScript,
		GuestPath:       guestPath,
		RootID:          entry.RootID,
		Branch:          entry.Branch,
		RelPath:         rel,
		BackingDir:      entry.PhysicalDir,
		BackingIdentity: backingID,
		EntryKind:       entry.Kind,
		IsDir:           false,
	}, nil
}

// RevalidatePythonBoundTarget verifies that a previously bound target still
// resolves to the same root, branch, type, and lossless backing identity
// before execution.
func RevalidatePythonBoundTarget(ctx context.Context, tc tools.ToolContext, layout PythonLayout, bound PythonBoundTarget) error {
	if reject := tools.ValidateRootsCurrent(tc); reject != nil {
		return reject
	}
	if err := tools.ValidateWorkerBranch(ctx, tc); err != nil {
		return err
	}
	if bound.BackingIdentity == "" {
		return toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
			"reason": "bound path is missing backing identity",
			"tool":   "python",
		})
	}
	entry, rel, ok := layout.MatchAbsolute(bound.GuestPath)
	if !ok || entry.RootID != bound.RootID || entry.Branch != bound.Branch || rel != bound.RelPath {
		if bound.IsDir {
			return &toolrejection.ToolReject{
				Code: policycode.CwdOutOfScope,
				Data: map[string]any{"cwd": bound.Submitted, "tool": "python"},
			}
		}
		return toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
			"reason": "bound path changed between approval and execution",
			"tool":   "python",
		})
	}
	if strings.HasPrefix(bound.BackingIdentity, "editor:") {
		if tc.Source.EditorDocuments == nil {
			return toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
				"reason": "bound editor script is no longer available",
				"tool":   "python",
			})
		}
		branch, berr := tc.SourceBranch(entry.RootID)
		if berr != nil {
			return toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
				"reason": "bound editor branch changed between approval and execution",
				"tool":   "python",
			})
		}
		curID := ""
		_ = tc.Source.EditorDocuments.VisitUnsavedDocuments(ctx, tc.Identity.ProjectID, branch, entry.RootID, rel, false, func(st tools.EditorDocumentState) error {
			if st.RootID == entry.RootID && st.Path == rel && st.ID != "" {
				curID = "editor:" + st.ID + ":" + strconv.FormatInt(st.Revision, 10)
			}
			return nil
		})
		if curID == "" || curID != bound.BackingIdentity {
			return toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
				"reason": "bound editor script changed between approval and execution",
				"tool":   "python",
			})
		}
		return nil
	}
	curID, curMode, err := probeConfinedEntryIdentity(entry, rel)
	if err != nil || curID == "" || curID != bound.BackingIdentity {
		return toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
			"reason": "bound path changed between approval and execution",
			"tool":   "python",
		})
	}
	if bound.IsDir {
		if !curMode.IsDir() {
			return toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
				"reason": "bound cwd is no longer a directory",
				"tool":   "python",
			})
		}
	} else if !curMode.IsRegular() {
		return toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
			"reason": "bound script is no longer a regular file",
			"tool":   "python",
		})
	}
	return nil
}

func probeConfinedEntryIdentity(entry PythonMountEntry, rel string) (string, fs.FileMode, error) {
	rootDir := filepath.FromSlash(entry.LogicalDir)
	if entry.PhysicalDir != "" {
		rootDir = filepath.FromSlash(entry.PhysicalDir)
	}
	rr, err := fseffect.OpenReadRoot(rootDir)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = rr.Close() }()
	targetRel := "."
	if rel != "" {
		targetRel = filepath.FromSlash(rel)
	}
	info, err := rr.Stat(targetRel, true, nil)
	if err != nil {
		return "", 0, err
	}
	if !info.POSIX && info.Inode == 0 {
		return "", info.Mode, nil
	}
	id := strconv.FormatUint(info.Device, 10) + ":" + strconv.FormatUint(info.Inode, 10)
	return id, info.Mode, nil
}

func validatePythonDirTarget(submitted string, entry PythonMountEntry, rel string) (PythonBoundTarget, error) {
	guestPath := joinGuestPosix(entry.LogicalDir, rel)
	if pythonruntime.IsReservedGuestPath(guestPath) {
		return PythonBoundTarget{}, &toolrejection.ToolReject{
			Code: policycode.CwdOutOfScope,
			Data: map[string]any{"cwd": submitted, "tool": "python"},
		}
	}
	backingID, mode, err := probeConfinedEntryIdentity(entry, rel)
	if err != nil || !mode.IsDir() {
		return PythonBoundTarget{}, &toolrejection.ToolReject{
			Code: policycode.CwdNotDirectory,
			Data: map[string]any{"cwd": submitted, "tool": "python"},
		}
	}
	return PythonBoundTarget{
		Submitted:       submitted,
		GuestPath:       guestPath,
		RootID:          entry.RootID,
		Branch:          entry.Branch,
		RelPath:         rel,
		BackingDir:      entry.PhysicalDir,
		BackingIdentity: backingID,
		EntryKind:       entry.Kind,
		IsDir:           true,
	}, nil
}
