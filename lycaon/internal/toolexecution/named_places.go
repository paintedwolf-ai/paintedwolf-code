package toolexecution

import (
	"context"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

// openNamedPlaces gives the host's own file access the path rules that hold for
// the call. A rule that asks is open at the places the call names, which the
// review has settled, and stays closed at any other place the call comes to.
func (e *Boundary) openNamedPlaces(ctx context.Context, tool string, args, inspectArgs map[string]any, tc *tools.ToolContext, confReq confine.Request) error {
	tc.Files.ClosedPlaces = pathrule.Close(confReq.PathRules)
	if tc.Files.ClosedPlaces == nil {
		return nil
	}
	targets := nativePathTargetsFromArgs(tool, inspectArgs, tc.Invocation.NativeOperation)
	if targets == nil {
		for _, path := range ResolvedApprovalFiles(tool, inspectArgs, *tc) {
			if path != "" {
				tc.Files.ClosedPlaces = tc.Files.ClosedPlaces.Open(path, pathrule.Write)
			}
		}
		return nil
	}
	// What one command only reads goes on one card.
	var asked []string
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
			asked = append(asked, path)
		}
		tc.Files.ClosedPlaces = tc.Files.ClosedPlaces.Open(path, access)
	}
	if len(asked) == 0 {
		return nil
	}
	// The card also names what the command changes, and its answer holds for the
	// openings that follow.
	tc.ShareActionReview(args)
	review, _ := e.fileReadReview(ctx, tool, args, *tc)
	if review == nil {
		return nil
	}
	return review(ctx, tc.Files.ApprovedFileAccess, tools.FileReads{Paths: asked})
}
