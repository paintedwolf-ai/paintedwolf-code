package toolexecution

import (
	"context"

	"github.com/lycaon/lycaon/internal/argv"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

// openNamedPlaces gives the host's own file access the path rules that hold for
// the call. A rule that asks is open at the places the call names, which the
// review has settled, and stays closed at any other place the call comes to.
func (e *Boundary) openNamedPlaces(ctx context.Context, tool string, args map[string]any, tc *tools.ToolContext, confReq confine.Request) error {
	tc.Files.ClosedPlaces = pathrule.Close(confReq.PathRules)
	if tc.Files.ClosedPlaces == nil {
		return nil
	}
	targets := nativePathTargetsFromArgs(tool, args, tc.Invocation.NativeOperation)
	if targets == nil {
		for _, path := range ResolvedApprovalFiles(tool, args, *tc) {
			if path != "" {
				tc.Files.ClosedPlaces = tc.Files.ClosedPlaces.Open(path, pathrule.Write)
			}
		}
		return nil
	}
	changes := tc.Invocation.Contract.Supports(toolcontract.CapabilityFileChange)
	for _, target := range targets {
		path, err := tools.ApprovalFilePath(*tc, target.Path)
		if err != nil {
			continue // The command refuses the operand itself.
		}
		access := pathrule.Read
		if target.Write {
			access = pathrule.Write
		}
		// A change is reviewed with its content later; a file it only reads is
		// asked about here.
		if rule, closed := tc.Files.ClosedPlaces.At(path, access); changes && !target.Write && closed && rule.Asks {
			if err := e.reviewNamedRead(ctx, tc, path); err != nil {
				return err
			}
		}
		tc.Files.ClosedPlaces = tc.Files.ClosedPlaces.Open(path, access)
	}
	return nil
}

// reviewNamedRead asks about one file that a changing command only reads. The
// question is a read of its own, so it does not carry the command's reviewed
// inputs, which stand for the change.
func (e *Boundary) reviewNamedRead(ctx context.Context, tc *tools.ToolContext, path string) error {
	read := *tc
	read.Invocation.NativeInputs = nil
	command := path
	if stages := tc.Invocation.NativeStages; len(stages) == 1 && len(stages[0].Argv) > 0 {
		command = argv.JoinCommandLine(nil, stages[0].Argv[0], stages[0].Argv[1:])
	}
	access, err := e.reviewOutsideRead(ctx, read, map[string]any{"command": command}, path)
	if err == nil {
		tc.Files.ApprovedFileAccess = append([]pathgrant.Path(nil), append(tc.Files.ApprovedFileAccess, access...)...)
	}
	return err
}
