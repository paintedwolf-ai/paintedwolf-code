package projectpaths

import (
	"context"
	"errors"
	"os"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// directoryBinding freezes the logical coordinate of the actual held cwd,
// independently of its original native spelling (which may contain links/..).
func (p *ProgramPaths) directoryBinding(ctx context.Context, bound BoundPath) (BoundPath, os.FileInfo, error) {
	file, err := bound.OpenLaunchMetadata(true)
	if err != nil {
		return BoundPath{}, nil, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return BoundPath{}, nil, err
	}
	if !info.IsDir() {
		return BoundPath{}, nil, &PathError{Code: policycode.CommandOperandInvalid, Operand: bound.Resolved.DisplayPath, Cause: errNotDirectory}
	}
	authority, err := authorityAddress(bound.Resolved.Root.Path, file.Name())
	if err != nil {
		return BoundPath{}, nil, err
	}
	logical, err := ResolveRead(ctx, p.boundary, p.context, authority)
	if err != nil {
		return BoundPath{}, nil, err
	}
	bound.Resolved.DisplayPath = logical.DisplayPath
	bound.Resolved.ScopeRel = logical.ScopeRel
	return bound, info, nil
}

// OpenCwd returns a held directory only after checking the invocation's captured
// cwd identity. Launch adapters retain this handle while freezing launch inputs.
func (p *ProgramPaths) OpenCwd(ctx context.Context) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p.cwd.Resolved.Abs == "" || p.cwd.Resolved.Abs == DatabaseDir(p.context) {
		return nil, invalidOperand("", "invocation cwd is not bound")
	}
	file, err := p.bindAuthority(ctx, p.cwd, false).OpenLaunchMetadata(true)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err == nil && !os.SameFile(info, p.cwdInfo) {
		err = invalidOperand(p.cwd.Resolved.DisplayPath, "invocation directory identity changed")
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

// StartFolderReject reports a launch that was refused its folder as the call's
// cwd refusal, or nil for any other error.
func StartFolderReject(ctx context.Context, err error, cwd string) error {
	var folder *confine.StartFolderError
	if !errors.As(err, &folder) {
		return nil
	}
	code := policycode.CwdOutOfScope
	if folder.Cause != nil {
		code = policycode.CwdNotDirectory
	}
	return callCwdReject(ctx, code, cwd, err)
}

// callCwdReject reports the command call's cwd field refusal under its own
// repair code, keeping the binding refusal's code; cancellation stays a
// cancellation.
func callCwdReject(ctx context.Context, code policycode.Code, cwd string, cause error) error {
	if ctx.Err() != nil {
		return cause
	}
	data := map[string]any{"cwd": cwd}
	var binding *toolrejection.ToolReject
	if errors.As(cause, &binding) {
		if binding.Code == policycode.ProjectHasNoRoots {
			return binding
		}
		data["binding_code"] = binding.Code.String()
	}
	return &toolrejection.ToolReject{Code: code, Data: data}
}
