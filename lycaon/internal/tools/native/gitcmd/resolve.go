package gitcmd

import (
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/native/mutation"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// Resolve names the catalog Git command that an argv invokes, or nothing for a
// subcommand that the catalog does not have.
func (o *Owners) Resolve(argv commandprogram.Fields) (string, bool) {
	spec, ok, err := commandprogram.ResolveCommand(argv)
	if err != nil || !ok || !strings.HasPrefix(spec.Name, "git ") {
		return "", false
	}
	return spec.Name, true
}

// PrepareGit serves the git umbrella command: it resolves the subcommand
// and binds it, or refuses an unsupported Git form.
func (o *Owners) PrepareGit(paths *projectpaths.ProgramPaths, filesystem *mutation.Owners, request commandprogram.OperationRequest) (Prepared, error) {
	name, ok := o.Resolve(request.Argv)
	if _, served := o.specs[name]; !ok || !served {
		if err := ValidateGlobalConfig(request.Argv); err != nil {
			return Prepared{}, err
		}
		return Prepared{}, o.unsupported(name, request)
	}
	request.OperationID = name
	return o.Prepare(paths, filesystem, request)
}

// unsupported refuses a Git form with the forms this command language runs.
func (o *Owners) unsupported(name string, request commandprogram.OperationRequest) error {
	word := "git"
	if len(request.Argv) > 1 {
		word = request.Argv[1].Value
	}
	if name != "" {
		word = name
	}
	return &toolrejection.ToolReject{Code: policycode.CommandNativeFormUnsupported, Data: map[string]any{
		"command": "git", "word": word, "expected": "a supported Git form: " + strings.Join(o.Commands(), ", "),
		"source_start_byte": request.Invocation.Span.StartByte, "source_end_byte": request.Invocation.Span.EndByte,
		"source_line": request.Invocation.Span.Line, "source_column": request.Invocation.Span.Column,
	}}
}
