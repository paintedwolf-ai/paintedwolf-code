package command

import (
	"context"
	"fmt"
	"io"
	"sort"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// OutputCommitter commits redirected stream output to durable storage.
type OutputCommitter func(ctx context.Context, tc tools.ToolContext, loc fseffect.Location, output io.Reader, appendMode bool) error

var defaultOutputCommitter OutputCommitter

// SetOutputCommitter registers the host write pipeline committer for redirected stream output.
func SetOutputCommitter(c OutputCommitter) {
	defaultOutputCommitter = c
}

// CommandIO resolves a plan's stream files with read/write scope checks and
// names the variables the process receives. hostEnv is what the host adds.
// Redirect scope failures emit WRITE_SCOPE_DENIED.
func CommandIO(ctx context.Context, boundary *sandbox.Boundary, tctx tools.ToolContext, plan commandsurface.Plan, hostEnv map[string]string, toolName string) (hostcmd.IOParams, error) {
	var out hostcmd.IOParams
	// The pipeline opens these files itself, after they were asked about here.
	var reads []string
	if err := exec.ValidateInlineEnv(hostEnv); err != nil {
		return out, toolrejection.RejectInvalidArguments(policycode.EnvKeyInvalid, map[string]any{"reason": err.Error()})
	}
	out.InlineEnv = hostEnv
	seenKeys := make(map[string]struct{})
	for k := range hostEnv {
		seenKeys[k] = struct{}{}
	}
	for _, st := range plan.Stages {
		for k := range st.Env {
			seenKeys[k] = struct{}{}
		}
	}
	if len(seenKeys) > 0 {
		keys := make([]string, 0, len(seenKeys))
		for k := range seenKeys {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out.EnvKeys = keys
	}

	redirect := &exec.RedirectSpec{
		Commit: func(commitCtx context.Context, loc fseffect.Location, output io.Reader, appendMode bool) error {
			return commitCommandOutput(commitCtx, tctx, loc, output, appendMode)
		},
	}
	for _, write := range plan.InlineWrites() {
		target, err := resolveOutputTarget(ctx, boundary, tctx, write.Path, toolName)
		if err != nil {
			return out, err
		}
		redirect.Bind(write.Written, target)
	}
	for _, read := range plan.InlineReads() {
		resolved, err := projectpaths.ResolveRead(ctx, boundary, tctx, read.Path)
		if err != nil {
			return out, err
		}
		reads = append(reads, resolved.Abs)
		redirect.Bind(read.Written, resolved.EffectLocation())
	}
	if err := tctx.ReviewFileReads(ctx, reads...); err != nil {
		return out, err
	}
	if len(redirect.Files) > 0 {
		out.Redirect = redirect
	}
	return out, nil
}

// resolveOutputTarget applies the write door's scope to one output file.
func resolveOutputTarget(ctx context.Context, boundary *sandbox.Boundary, tctx tools.ToolContext, path, toolName string) (fseffect.Location, error) {
	resolved, err := projectpaths.ResolveWrite(ctx, boundary, tctx, path)
	if err != nil {
		return fseffect.Location{}, redirectWriteScopeReject(ctx, boundary, tctx, path, tctx.ProfileID(), toolName, err)
	}
	if err := assertProfileWriteScope(ctx, boundary, tctx, path, toolName); err != nil {
		return fseffect.Location{}, redirectWriteScopeReject(ctx, boundary, tctx, resolved.DisplayPath, tctx.ProfileID(), toolName, err)
	}
	return resolved.EffectLocation(), nil
}

func commitCommandOutput(ctx context.Context, tc tools.ToolContext, loc fseffect.Location, output io.Reader, appendMode bool) error {
	if defaultOutputCommitter == nil {
		return fmt.Errorf("output committer not configured")
	}
	return defaultOutputCommitter(ctx, tc, loc, output, appendMode)
}
