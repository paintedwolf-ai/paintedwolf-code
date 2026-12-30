package git

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/commandmode"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// gitSpecs are the catalog's Git commands keyed by their subcommand words.
var gitSpecs = sync.OnceValue(func() map[string]toolcontract.CommandSpecification {
	specs := map[string]toolcontract.CommandSpecification{}
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	if err != nil {
		return specs
	}
	for _, spec := range catalog.Commands {
		if words := strings.Fields(spec.Name); len(words) > 1 && words[0] == "git" {
			specs[strings.Join(words[1:], " ")] = spec
		}
	}
	return specs
})

// ReadForm reports whether args bind to a catalog Git form that only reads:
// the argv binds through the command's declared grammar, and the command
// declares only reads or the bound form selects a read-only effect mode or
// operation mode. An argv the grammar does not bind is never admitted.
func ReadForm(args []string) bool {
	if len(args) == 0 {
		return false
	}
	specs := gitSpecs()
	spec, ok := toolcontract.CommandSpecification{}, false
	if len(args) > 1 {
		spec, ok = specs[args[0]+" "+args[1]]
	}
	if !ok {
		spec, ok = specs[args[0]]
	}
	if !ok {
		return false
	}
	argv := commandprogram.Fields{{Value: "git"}}
	for _, arg := range args {
		argv = append(argv, commandprogram.Field{Value: arg})
	}
	bound, err := commandmode.BindSearchArgv(spec, argv)
	if err != nil {
		return false
	}
	if spec.ReadsOnly() {
		return true
	}
	facts := commandmode.Facts(bound)
	facts.Pathspec = bound.EndOfOptions
	return spec.SelectsReadOnlyForm(facts)
}

// ReadCommandTimeout bounds one read command.
const ReadCommandTimeout = 2 * time.Minute

// CommandReader is the stateless hermetic Git read door.
type CommandReader struct {
	// Excluded are pathspecs of files the output leaves out.
	Excluded []string
}

// WithExcluded adds the pathspecs of files to leave out to a read command. A
// history keeps every commit that changes another file: without --full-history
// a pathspec also drops the commits of side branches.
func WithExcluded(args, excluded []string) []string {
	if len(excluded) == 0 {
		return args
	}
	out := []string{args[0]}
	if args[0] == "log" {
		out = append(out, "--full-history")
	}
	return append(append(out, args[1:]...), excluded...)
}

// ReadCommand runs one catalog-bound read-only Git command in dir and streams
// Git's own stdout to stdout. It returns Git's diagnostics and exit status.
// The invocation is hermetic: hooks, pager, editor, external diff and
// textconv drivers, fsmonitor and global configuration are disabled, and
// optional locks are off; config is the caller's allowlisted -c overrides.
func (r CommandReader) ReadCommand(ctx context.Context, dir string, args, config []string, stdout io.Writer) ([]byte, int, error) {
	if !ReadForm(args) {
		return nil, -1, fmt.Errorf("git: %q is not a read command", firstArg(args))
	}
	if args[0] == "config" {
		local, err := configReadArgv(args)
		if err != nil {
			return nil, -1, err
		}
		args = local
	}
	opts := hermeticOpts(ReadCommandTimeout)
	opts.ExtraConfig = append([]string{"color.ui=false"}, config...)
	return gitexec.RunTo(ctx, dir, WithExcluded(args, r.Excluded), opts, stdout)
}

func firstArg(args []string) string {
	if len(args) == 0 {
		return ""
	}
	return args[0]
}
