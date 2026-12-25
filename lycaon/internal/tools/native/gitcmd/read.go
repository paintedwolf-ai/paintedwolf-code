package gitcmd

import (
	"context"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/commandmode"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/pathreads"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// command is one bound Git invocation: its global -C directories and
// allowlisted -c overrides, and the subcommand argv Git receives.
type command struct {
	spec                  toolcontract.CommandSpecification
	dirs                  commandprogram.Fields
	config                []string
	args                  []string
	beforeDash, afterDash []string
	movesWithTime         bool
}

// allowedConfig are the -c overrides a command may set, keyed by lowercase
// name: each narrows what Git runs or how it prints, or names the identity a
// commit records or the branch a new repository starts on.
var allowedConfig = map[string]func(string) bool{
	"core.fsmonitor":     oneOf("false"),
	"core.pager":         oneOf("cat"),
	"color.ui":           oneOf("false", "never", "auto"),
	"core.quotepath":     oneOf("true", "false", "on", "off", "yes", "no", "1", "0"),
	"user.name":          nonEmpty,
	"user.email":         nonEmpty,
	"init.defaultbranch": nonEmpty,
}

func oneOf(values ...string) func(string) bool {
	return func(value string) bool {
		for _, allowed := range values {
			if strings.EqualFold(value, allowed) {
				return true
			}
		}
		return false
	}
}

func nonEmpty(value string) bool { return value != "" }

// configValue is the last -c override for key, as Git applies them in order.
func (c *command) configValue(key string) string {
	value := ""
	for _, kv := range c.config {
		if k, v, _ := strings.Cut(kv, "="); strings.EqualFold(k, key) {
			value = v
		}
	}
	return value
}

// parseCommand splits the bound argv into globals and the subcommand argv.
// The binder has admitted every word, so Git receives the words as written
// after the subcommand; only global options are taken apart.
func parseCommand(spec toolcontract.CommandSpecification, argv commandprogram.Fields, bound commandprogram.BoundArgv) (*command, error) {
	names := strings.Fields(spec.Name)
	c := &command{spec: spec, movesWithTime: movesWithTime(bound)}
	i := 1
	for i < len(argv) && argv[i].Value != names[1] {
		word := argv[i].Value
		switch {
		case word == "-C" || word == "-c":
			if i+1 >= len(argv) {
				return nil, operandInvalid(spec, word, "a value for "+word)
			}
			c.addGlobal(word, argv[i+1])
			i += 2
		case strings.HasPrefix(word, "-C") || strings.HasPrefix(word, "-c"):
			c.addGlobal(word[:2], argv[i].SliceFrom(2))
			i++
		case word == "--no-pager":
			i++
		default:
			return nil, operandInvalid(spec, word, "a global option before "+names[1])
		}
	}
	i += len(names) - 1
	if i > len(argv) {
		return nil, operandInvalid(spec, spec.Name, "the "+spec.Name+" subcommand")
	}
	if err := validateConfigOverrides(spec.Name, spec.Argv, c.config); err != nil {
		return nil, err
	}
	c.args = normalizeAttachedGitOptions(spec.Name, append(append([]string{}, names[1:]...), argv[i:].Values()...))
	c.beforeDash, c.afterDash = splitDashOperands(spec, c.args, bound)
	rule := readForms[spec.Name]
	if rule == nil {
		rule = mutateForms[spec.Name]
	} else if !spec.SelectsReadOnlyForm(commandmode.Facts(bound)) {
		return nil, operandInvalid(spec, spec.Name, spec.Argv)
	}
	if err := rule(spec, bound); err != nil {
		return nil, err
	}
	if err := formatPlaceholders(spec, bound); err != nil {
		return nil, err
	}
	if spec.Name == "git shortlog" && len(c.beforeDash) == 0 {
		// Without a revision Git would read a log from standard input.
		c.args = withDefaultRevision(c.args, "HEAD")
	}

	return c, nil
}

func (c *command) addGlobal(flag string, value commandprogram.Field) {
	if flag == "-C" {
		c.dirs = append(c.dirs, value)
		return
	}
	c.config = append(c.config, value.Value)
}

func normalizeAttachedGitOptions(name string, args []string) []string {
	if name != "git diff" && name != "git status" {
		return args
	}
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			out = append(out, args[i:]...)
			break
		}
		if i+1 < len(args) && args[i+1] != "--" {
			switch {
			case name == "git diff" && args[i] == "-U":
				out = append(out, "-U"+args[i+1])
				i++
				continue
			case name == "git diff" && args[i] == "--unified":
				out = append(out, "--unified="+args[i+1])
				i++
				continue
			case name == "git status" && args[i] == "--untracked-files":
				out = append(out, "--untracked-files="+args[i+1])
				i++
				continue
			}
		}
		out = append(out, args[i])
	}
	return out
}

// operandRule refuses operand shapes that would make a read form write or
// reach the network.
type operandRule func(toolcontract.CommandSpecification, commandprogram.BoundArgv) error

func anyOperands(toolcontract.CommandSpecification, commandprogram.BoundArgv) error { return nil }

func noOperands(spec toolcontract.CommandSpecification, bound commandprogram.BoundArgv) error {
	if operands := bound.Operands(); len(operands) > 0 {
		return operandInvalid(spec, operands[0].Value, "no operands")
	}
	return nil
}

func blameOperands(spec toolcontract.CommandSpecification, bound commandprogram.BoundArgv) error {
	if len(bound.Operands()) == 0 {
		return operandInvalid(spec, spec.Name, "a PATH")
	}
	return nil
}

// tagOperands: tag lists only with -l/--list.
func tagOperands(spec toolcontract.CommandSpecification, bound commandprogram.BoundArgv) error {
	if len(bound.Operands()) == 0 && !has(bound, "-l") {
		return operandInvalid(spec, spec.Name, "-l or --list")
	}
	return nil
}

func revListOperands(spec toolcontract.CommandSpecification, bound commandprogram.BoundArgv) error {
	if len(bound.Operands()) == 0 {
		return operandInvalid(spec, spec.Name, "a REF_RANGE")
	}
	return nil
}

func mergeBaseOperands(spec toolcontract.CommandSpecification, bound commandprogram.BoundArgv) error {
	if operands := bound.Operands(); len(operands) != 2 {
		return operandInvalid(spec, spec.Name, "two REFs")
	}
	return nil
}

// remoteOperands admits listing and get-url; remote show and every other
// subcommand either writes or contacts the remote.
func remoteOperands(spec toolcontract.CommandSpecification, bound commandprogram.BoundArgv) error {
	operands := bound.Operands().Values()
	switch {
	case len(operands) == 0:
		return nil
	case len(operands) == 2 && operands[0] == "get-url" && !has(bound, "-v"):
		return nil
	}
	return operandInvalid(spec, operands[0], "-v or get-url NAME")
}

// configOperands: exactly one read action and nothing that sets a value.
func configOperands(spec toolcontract.CommandSpecification, bound commandprogram.BoundArgv) error {
	actions := 0
	for _, key := range []string{"--get", "--get-regexp", "--list", "-l"} {
		actions += len(bound.Options(key))
	}
	if actions != 1 {
		return operandInvalid(spec, spec.Name, "exactly one of --get KEY, --get-regexp PATTERN or --list")
	}
	return noOperands(spec, bound)
}

// reflogOperands admits the listing: an optional show and at most one REF.
func reflogOperands(spec toolcontract.CommandSpecification, bound commandprogram.BoundArgv) error {
	operands := bound.Operands().Values()
	if len(operands) > 0 && operands[0] == "show" {
		operands = operands[1:]
	}
	if len(operands) > 1 {
		return operandInvalid(spec, operands[0], "show and at most one REF")
	}
	if len(operands) == 1 && reflogSubcommands[operands[0]] {
		return operandInvalid(spec, operands[0], "show and at most one REF")
	}
	return nil
}

// reflogSubcommands change or inspect reflogs other than by listing.
var reflogSubcommands = map[string]bool{"expire": true, "delete": true, "drop": true, "exists": true, "list": true}

func lsTreeOperands(spec toolcontract.CommandSpecification, bound commandprogram.BoundArgv) error {
	if len(bound.Operands()) == 0 {
		return operandInvalid(spec, spec.Name, "a tree-ish REV")
	}
	return nil
}

// catFileOperands takes exactly one query and one object; batch modes are
// not catalogued, so one call answers one object.
func catFileOperands(spec toolcontract.CommandSpecification, bound commandprogram.BoundArgv) error {
	queries := 0
	for _, key := range []string{"-t", "-s", "-p", "-e"} {
		if has(bound, key) {
			queries++
		}
	}
	if queries != 1 || len(bound.Operands()) != 1 {
		return operandInvalid(spec, spec.Name, "exactly one of -t, -s, -p or -e and one OBJECT")
	}
	return nil
}

// formatPlaceholders refuses signature placeholders, which make Git run a
// verification program.
func formatPlaceholders(spec toolcontract.CommandSpecification, bound commandprogram.BoundArgv) error {
	for _, option := range bound.Options("--format") {
		for _, value := range option.Values {
			if strings.Contains(value.Value, "%G") || strings.Contains(value.Value, "%(signature") {
				return operandInvalid(spec, value.Value, "a format without signature placeholders")
			}
		}
	}
	return nil
}

// movesWithTime reports a revision, date format or placeholder that Git reads
// against the present time.
func movesWithTime(bound commandprogram.BoundArgv) bool {
	for _, option := range bound.Options("--date") {
		for _, value := range option.Values {
			if strings.HasPrefix(value.Value, "relative") || strings.HasPrefix(value.Value, "human") {
				return true
			}
		}
	}
	for _, option := range bound.Options("--format") {
		for _, value := range option.Values {
			for _, placeholder := range []string{"%ar", "%cr", "%ah", "%ch", ":relative", ":human"} {
				if strings.Contains(value.Value, placeholder) {
					return true
				}
			}
		}
	}
	return slices.ContainsFunc(bound.Operands().Values(), func(revision string) bool {
		_, selector, found := strings.Cut(revision, "@{")
		selector, _, _ = strings.Cut(selector, "}")
		if !found || slices.Contains([]string{"u", "upstream", "push"}, strings.ToLower(selector)) {
			return false
		}
		_, err := strconv.Atoi(selector)
		return err != nil
	})
}

func has(bound commandprogram.BoundArgv, key string) bool {
	_, ok := bound.Last(key)
	return ok
}

func operandInvalid(spec toolcontract.CommandSpecification, word, expected string) error {
	return &toolrejection.ToolReject{Code: policycode.CommandOperandInvalid, Data: map[string]any{
		"command": spec.Name, "word": word, "expected": expected, "reason": expected, "expected_form": spec.Argv}}
}

// run resolves the directory and repository, then streams Git's output.
// Git's own fatal messages and status 128 stand for a missing -C directory
// or a directory outside any repository.
func (p Prepared) run(ctx context.Context, tc tools.ToolContext, streams commandprogram.Streams) (int, error) {
	if p.command.movesWithTime {
		pathreads.From(ctx).Unfollowed()
	}
	stderr := streams.Error
	if stderr == nil {
		stderr = io.Discard
	}
	dir, repo, status, err := resolveCommandRepo(ctx, p, tc, stderr, false)
	if err != nil || status != 0 {
		return status, err
	}
	if err := p.prepareWorktree(ctx); err != nil {
		return 0, err
	}
	out := &meteredOutput{ctx: ctx, w: streams.Output, maximum: p.owners.limit("stream_bytes")}
	if out.w == nil {
		out.w = io.Discard
	}
	diagnostics, status, err := (git.CommandReader{}).ReadCommand(ctx, dir, p.command.args, p.command.config, out)
	if out.err != nil {
		return 0, out.err
	}
	if err != nil {
		var coded interface{ Code() policycode.Code }
		if errors.As(err, &coded) {
			return 0, errors.Join(err, &toolrejection.ToolReject{Code: coded.Code(), Data: map[string]any{"command": p.command.spec.Name}})
		}
		return 0, err
	}
	if _, werr := stderr.Write(diagnostics); werr != nil {
		return 0, werr
	}
	if status == 0 {
		tc.RecordCheckoutUsed(context.WithoutCancel(ctx), repo.Root, p.activityID(tc))
	}
	return status, nil
}

// meteredOutput bounds stdout by stream_bytes and remembers the refusal, so
// a cut stream is never reported as Git's own failure.
type meteredOutput struct {
	ctx              context.Context
	w                io.Writer
	maximum, written int64
	err              error
}

func (o *meteredOutput) Write(p []byte) (int, error) {
	if o.err != nil {
		return 0, o.err
	}
	if err := o.ctx.Err(); err != nil {
		o.err = err
		return 0, err
	}
	if o.maximum > 0 && o.written+int64(len(p)) > o.maximum {
		o.err = &toolrejection.ToolReject{Code: policycode.CommandLimitExceeded, Data: map[string]any{"limit_id": "stream_bytes", "resource_unit": "bytes", "maximum": o.maximum, "observed": o.written + int64(len(p))}}
		return 0, o.err
	}
	n, err := o.w.Write(p)
	o.written += int64(n)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	if err != nil {
		o.err = err
	}
	return n, err
}

func withDefaultRevision(args []string, rev string) []string {
	for i, arg := range args {
		if arg == "--" {
			return append(append(append([]string{}, args[:i]...), rev), args[i:]...)
		}
	}
	return append(args, rev)
}
