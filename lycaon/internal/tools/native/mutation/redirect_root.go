package mutation

import (
	"context"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// RedirectRootReview asks for write authority covering an output redirect subject.
type RedirectRootReview func(ctx context.Context, tc tools.ToolContext, executionID, operator string, subject pathgrant.Subject) (tools.ToolContext, error)

// RedirectReadReview asks for read access to an input redirect or sourced
// script where the file needs an answer.
type RedirectReadReview func(ctx context.Context, tc tools.ToolContext, read tools.RedirectRead) (tools.ToolContext, error)

// bindOutput carries the reviewed location into both the binding and the revision capture.
func (p *Publication) bindOutput(ctx context.Context, destination commandprogram.OutputDestination) (projectpaths.BoundPath, tools.ToolContext, error) {
	path := destination.Target.Value
	tc := p.Tools
	bound, err := p.Program.Paths.Bind(ctx, path, true)
	if err == nil && bound.Resolved.External && bound.Resolved.Abs != "" {
		tc = withExplicitRedirectTarget(tc, bound.Resolved.Abs)
		return bound, tc, nil
	}
	if err != nil && filepath.IsAbs(path) {
		subject, subErr := pathgrant.OutputRedirectSubject(path)
		if pathgrant.IsPathTooLong(subErr) {
			return bound, tc, &toolrejection.ToolReject{
				Code: policycode.SandboxPathTooLong,
				Data: map[string]any{"path": path, "operator": destination.Redirect.Operator},
			}
		}
		if p.ReviewRoot == nil || !p.reviewable(err, path, true) || subErr != nil {
			return bound, tc, err
		}
		tc, err = p.ReviewRoot(ctx, tc, destination.Invocation.Identity.ExecutionID, destination.Redirect.Operator, subject)
		if err != nil {
			return bound, tc, err
		}
		bound, tc, err = p.rebind(ctx, tc, subject.Path, true)
		if err == nil && bound.Resolved.External && bound.Resolved.Abs != "" {
			tc = withExplicitRedirectTarget(tc, bound.Resolved.Abs)
		}
		return bound, tc, err
	}
	return bound, tc, err
}

func withExplicitRedirectTarget(tc tools.ToolContext, abs string) tools.ToolContext {
	canonical := fspath.CanonicalPath(abs)
	if canonical == "" {
		canonical = filepath.Clean(abs)
	}
	for _, existing := range tc.Files.ExplicitWriteTargets {
		if confine.PathEqual(existing.Path, canonical) {
			return tc
		}
	}
	tc.Files.ExplicitWriteTargets = append(slices.Clone(tc.Files.ExplicitWriteTargets), tools.ExplicitWriteTarget{
		Path:      canonical,
		ExactFile: true,
	})
	return tc
}

// bindReviewedInput binds the file of a command's own redirect with the access
// that command was admitted with.
func (p *Publication) bindReviewedInput(ctx context.Context, files tools.InvocationFiles, path string) (projectpaths.BoundPath, tools.ToolContext, error) {
	tc := p.Tools
	tc.Files = files
	return p.rebind(ctx, tc, path, false)
}

// bindInput carries reviewed read access into both the binding and the stream open.
func (p *Publication) bindInput(ctx context.Context, operator, path, at string, use toolcontract.ReadUse) (projectpaths.BoundPath, tools.ToolContext, error) {
	tc := p.Tools
	bound, err := p.Program.Paths.Bind(ctx, path, false)
	if err != nil && filepath.IsAbs(path) {
		subject, subErr := pathgrant.InputRedirectSubject(path)
		if pathgrant.IsPathTooLong(subErr) {
			return bound, tc, &toolrejection.ToolReject{
				Code: policycode.SandboxPathTooLong,
				Data: map[string]any{"path": path, "operator": operator},
			}
		}
		if p.ReviewRead == nil || !p.reviewable(err, path, false) || subErr != nil {
			return bound, tc, err
		}
		tc, err = p.ReviewRead(ctx, tc, tools.RedirectRead{Operator: operator, Path: subject.Path, At: at, Closed: true, Use: use})
		if err != nil {
			return bound, tc, err
		}
		return p.rebind(ctx, tc, subject.Path, false)
	}
	if err == nil && p.ReviewRead != nil && !bound.Null {
		tc, err = p.ReviewRead(ctx, tc, tools.RedirectRead{Operator: operator, Path: bound.Resolved.Abs, At: at, Use: use})
	}
	return bound, tc, err
}

// reviewable reports a refused absolute path outside the attached folders that
// an approval could open. Worker branches and engine state never ask.
func (p *Publication) reviewable(err error, path string, write bool) bool {
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != policycode.SurveyPathEscape || !filepath.IsAbs(path) {
		return false
	}
	host := p.Tools.Host
	return p.Tools.Source.WorkerBranchRoot == "" &&
		!confine.ControlPlanePathDenied(path, write, host.SessionScratchDir, host.SessionOutputDir)
}

func (p *Publication) rebind(ctx context.Context, tc tools.ToolContext, path string, write bool) (projectpaths.BoundPath, tools.ToolContext, error) {
	frame, err := p.Program.Paths.Rebind(ctx, tc)
	if err != nil {
		return projectpaths.BoundPath{}, tc, err
	}
	bound, err := frame.Bind(ctx, path, write)
	return bound, tc, err
}
