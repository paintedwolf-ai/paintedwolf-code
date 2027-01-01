package projectpaths

import (
	"context"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// ReadReview asks a person about reading path and returns the access a yes gives.
type ReadReview func(ctx context.Context, tc tools.ToolContext, path string) (tools.ToolContext, error)

// Reviewable reports a refused absolute path outside the attached folders that
// an approval could open. Worker branches and the app's own storage never ask.
func Reviewable(tc tools.ToolContext, err error, path string, write bool) bool {
	reject := toolrejection.AsToolReject(err)
	return reject != nil && reject.Code == policycode.SurveyPathEscape && filepath.IsAbs(path) &&
		tc.Source.WorkerBranchRoot == "" &&
		!appStorage(tc, path, write)
}

// appStorage reports a path in what the app keeps for itself, such as its
// database and the recovery copies inside a project.
func appStorage(tc tools.ToolContext, path string, write bool) bool {
	return confine.ControlPlanePathDenied(path, write, tc.Host.SessionScratchDir, tc.Host.SessionOutputDir) ||
		settingsoverlay.HasRecoverySegment(path) || settingsoverlay.IsRecoveryOnlyDir(path)
}

// PreparedForChange gives the frame in which a change outside the attached
// folders can be prepared. The review of that change then asks about the place
// together with what changes there, so a call that can ask nobody keeps the
// refusal.
func (p *ProgramPaths) PreparedForChange(ctx context.Context, operand string, refusal error) (*ProgramPaths, error) {
	path := p.Absolute(operand)
	if p.context.Files.FileChangeAsks == nil || !Reviewable(p.context, refusal, path, true) {
		return nil, refusal
	}
	tc := p.context
	tc.Files.PreparedFileAccess = append(slices.Clone(tc.Files.PreparedFileAccess), pathgrant.Path{Path: pathgrant.Canonical(path), Access: pathgrant.AccessWrite})
	return p.Rebind(ctx, tc)
}

// Reviewed gives the frame that a yes about the refused operand opens. It
// returns the refusal when no answer could open the place.
func (p *ProgramPaths) Reviewed(ctx context.Context, operand string, refusal error, review ReadReview) (*ProgramPaths, error) {
	path := p.Place(operand, false)
	if review == nil || !Reviewable(p.context, refusal, path, false) {
		return nil, refusal
	}
	tc, err := review(ctx, p.context, path)
	if err != nil {
		return nil, err
	}
	return p.Rebind(ctx, tc)
}

// Place is where an operand leads for a question about it: the file outside that
// a link in the project reaches, else the operand's own absolute path.
func (p *ProgramPaths) Place(operand string, write bool) string {
	if strings.HasPrefix(operand, "@") {
		return operand
	}
	return Place(p.context, p.Absolute(operand), write)
}

// Place names an absolute path by the file outside the attached folders that a
// link in them reaches. Every other path, and a worker's, keeps its name.
func Place(tc tools.ToolContext, abs string, write bool) string {
	if tc.Source.WorkerBranchRoot == "" {
		if reached := pathgrant.LeadsOutside(abs, workspaceRoots(tc), write); reached != "" {
			return reached
		}
	}
	return abs
}

// Absolute places an operand in the working directory without following links.
func (p *ProgramPaths) Absolute(operand string) string {
	if filepath.IsAbs(operand) {
		return operand
	}
	return filepath.Join(p.cwd.Resolved.Abs, operand)
}
