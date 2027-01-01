package mutation

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/errornode"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// invocation is one utility run: its bound argv, streams and effects so far.
type invocation struct {
	ctx     context.Context
	owners  *Owners
	tc      tools.ToolContext
	paths   *projectpaths.ProgramPaths
	request commandprogram.OperationRequest
	spec    toolcontract.CommandSpecification
	argv    commandprogram.BoundArgv
	// redirects saves a text with secrets as the shell's own > would.
	redirects commandprogram.OutputPublication
	input     io.Reader
	stdout    io.Writer
	stderr    io.Writer
	status    int
	// effects counts mutations that committed, so a later stop reports them.
	effects   int
	uncertain bool
	// evidence is the utility's own receipt evidence, such as failed hunks.
	evidence toolcontract.OperationEvidence
}

func newInvocation(ctx context.Context, p Prepared, tc tools.ToolContext, streams commandprogram.Streams) *invocation {
	inv := &invocation{ctx: ctx, owners: p.owners, tc: tc, paths: p.program.Paths, request: p.request, spec: p.spec, argv: p.Argv, redirects: p.program.Redirects,
		input: streams.Input, stdout: streams.Output, stderr: streams.Error}
	if inv.input == nil {
		inv.input = commandprogram.NullInput()
	}
	if inv.stdout == nil {
		inv.stdout = io.Discard
	}
	if inv.stderr == nil {
		inv.stderr = io.Discard
	}
	return inv
}

func (inv *invocation) name() string { return inv.spec.Name }

func (inv *invocation) flag(key string) bool {
	_, ok := inv.argv.Last(key)
	return ok
}

func (inv *invocation) value(key string) (string, bool) {
	option, ok := inv.argv.Last(key)
	if !ok || len(option.Values) == 0 {
		return "", false
	}
	return option.Values[0].Value, true
}

func (inv *invocation) operands() []string { return inv.argv.Operands().Values() }

// fail reports one operand's ordinary failure as the utility would and keeps
// going; the final status records it.
func (inv *invocation) fail(operand, reason string) {
	_, _ = fmt.Fprintf(inv.stderr, "%s: %s: %s\n", inv.name(), operand, reason)
	inv.status = max(inv.status, 1)
}

// copied ends a copy that lacks files with the status the utility gives when it
// cannot read one, so the next step does not take the copy for complete.
func (inv *invocation) copied(err error, lacksStatus int) error {
	if files := sandbox.LeftOutFilesFrom(inv.ctx); err == nil && files != nil && files.CopyLacks() {
		inv.status = max(inv.status, lacksStatus)
	}
	return err
}

func (inv *invocation) usage(word, reason string) error {
	return projectpaths.RefuseOperand(inv.name(), inv.spec.Argv, word, reason)
}

// unsupportedForm refuses a catalogued spelling this frontend cannot perform
// honestly; it never approximates it or falls back to an installed binary.
func (inv *invocation) unsupportedForm(word, reason string) error {
	return &toolrejection.ToolReject{Code: policycode.CommandNativeFormUnsupported, Data: map[string]any{
		"command": inv.name(), "word": word, "expected": reason, "expected_form": inv.spec.Argv}}
}

// resolve binds one operand. A place outside the attached folders that the
// command's words did not name asks here when it is read, and at its change
// when it is written.
func (inv *invocation) resolve(operand string, write bool) (projectpaths.BoundPath, error) {
	bound, err := inv.paths.Bind(inv.ctx, operand, write)
	if err == nil {
		return bound, nil
	}
	var paths *projectpaths.ProgramPaths
	if write {
		paths, err = inv.paths.PreparedForChange(inv.ctx, operand, err)
	} else {
		paths, err = inv.paths.Reviewed(inv.ctx, operand, err, inv.owners.ReviewRead)
	}
	if err != nil {
		return projectpaths.BoundPath{}, err
	}
	inv.paths = paths
	inv.tc.Files.ApprovedFileAccess = paths.ToolContext().Files.ApprovedFileAccess
	inv.tc.Files.PreparedFileAccess = paths.ToolContext().Files.PreparedFileAccess
	return inv.paths.Bind(inv.ctx, operand, write)
}

// bindStructured resolves a write path without saving any draft until the
// command has selected its final target and checked its prerequisites.
func (inv *invocation) bindStructured(operand string) (projectpaths.BoundPath, error) {
	bound, err := inv.resolve(operand, true)
	if err != nil {
		return projectpaths.BoundPath{}, selectionError(operand, err)
	}
	if bound.Null {
		return projectpaths.BoundPath{}, inv.usage(operand, "a filesystem path, not the null device")
	}
	return bound, nil
}

// bindWritePath resolves one write operand without saving open editor drafts to
// disk, so operations that review before writing/removing can ask first.
func bindWritePath(inv *invocation, operand string) (projectpaths.BoundPath, error) {
	bound, err := inv.resolve(operand, true)
	if err != nil {
		return projectpaths.BoundPath{}, selectionError(operand, err)
	}
	if bound.Null {
		return projectpaths.BoundPath{}, inv.usage(operand, "a filesystem path, not the null device")
	}
	return bound, nil
}

// bind resolves one operand through the invocation cwd under mutation or
// read scope and returns the absolute address the owner re-resolves.
func (inv *invocation) bind(operand string, write bool) (projectpaths.BoundPath, error) {
	bound, err := inv.resolve(operand, write)
	if err != nil {
		return projectpaths.BoundPath{}, selectionError(operand, err)
	}
	if bound.Null {
		return projectpaths.BoundPath{}, inv.usage(operand, "a filesystem path, not the null device")
	}
	if write {
		if err := inv.owners.Revisions.SaveDrafts(inv.ctx, inv.tc, bound.Resolved.Abs, false); err != nil {
			return projectpaths.BoundPath{}, err
		}
	}
	return bound, nil
}

// bindInput binds a path whose bytes a write carries elsewhere: a copy source
// or an archive member. The person's unsaved text there is saved first, so the
// copy carries what they see.
func (inv *invocation) bindInput(operand string) (projectpaths.BoundPath, error) {
	bound, err := inv.bind(operand, false)
	if err != nil {
		return projectpaths.BoundPath{}, err
	}
	// Binding for reading accepts an address below an ordinary file, and the
	// copy would report it as a protected path.
	if _, err := os.Lstat(bound.Resolved.Abs); errors.Is(err, syscall.ENOTDIR) {
		return projectpaths.BoundPath{}, selectionError(operand, err)
	}
	if err := native.SaveResolvedDrafts(inv.ctx, inv.tc, bound.Resolved, true); err != nil {
		return projectpaths.BoundPath{}, err
	}
	return bound, nil
}

// recordPin retains one capture for this execution before its effect.
func (inv *invocation) recordPin(pin toolcontract.ExecutionRevision) error {
	return inv.owners.Pins.AppendRevisionPin(inv.ctx, inv.request.Invocation.Identity.ExecutionID, pin)
}

// ordinaryCodes are owner refusals the utilities report on stderr and survive.
var ordinaryCodes = map[string]string{
	policycode.DeleteNotFound.String(): projectpaths.UtilityMessage(syscall.ENOENT), policycode.MoveNotFound.String(): projectpaths.UtilityMessage(syscall.ENOENT), policycode.CopyNotFound.String(): projectpaths.UtilityMessage(syscall.ENOENT),
	policycode.ReadPathNotFound.String(): projectpaths.UtilityMessage(syscall.ENOENT), policycode.DeleteNotEmpty.String(): projectpaths.UtilityMessage(syscall.ENOTEMPTY), policycode.DeleteIsDirectory.String(): projectpaths.UtilityMessage(syscall.EISDIR),
	policycode.MoveIsDirectory.String(): projectpaths.UtilityMessage(syscall.EISDIR), policycode.CopyIsDirectory.String(): projectpaths.UtilityMessage(syscall.EISDIR), policycode.MkdirFileExists.String(): projectpaths.UtilityMessage(syscall.EEXIST),
}

// ordinary classifies an operand failure the utility survives. Authority,
// review, budget and conflict refusals stay typed stops.
func ordinary(err error) (string, bool) {
	if reject := toolrejection.AsToolReject(err); reject != nil {
		reason, ok := ordinaryCodes[reject.Code.String()]
		return reason, ok
	}
	var pathErr *projectpaths.PathError
	if errors.As(err, &pathErr) || errors.Is(err, fseffect.ErrDestinationExists) {
		return "", false
	}
	if errors.Is(err, os.ErrNotExist) {
		return projectpaths.UtilityMessage(syscall.ENOENT), true
	}
	if errors.Is(err, os.ErrExist) {
		return projectpaths.UtilityMessage(syscall.EEXIST), true
	}
	return "", false
}

// settle turns the utility's ordinary status or stop into one producer
// result carrying the utility's evidence.
func (inv *invocation) settle(err error) (toolcontract.ProducerResult, error) {
	if failure := errornode.Direct[*projectpaths.UtilityError](err); failure != nil {
		inv.fail(failure.Operand, failure.Message)
		err = nil
	}
	result, err := inv.outcome(err)
	if inv.evidence.Kind != "" && result.Evidence.Kind == "" {
		result.Evidence = inv.evidence
	}
	return result, err
}

func (inv *invocation) outcome(err error) (toolcontract.ProducerResult, error) {
	var domain toolcontract.ProducerFailure
	if errors.As(err, &domain) {
		return domain.ProducerResult(), err
	}
	err = tools.CommandResourceRejection(err)
	if inv.owners != nil {
		err = native.ProgramWriteScopeReject(inv.ctx, inv.owners.Revisions.Boundary, inv.tc, inv.tc.ProfileID(), inv.name(), err)
	}
	certainty := toolcontract.EffectNone
	if inv.effects > 0 {
		certainty = toolcontract.EffectCompleted
	} else if inv.uncertain {
		certainty = toolcontract.EffectUnknown
	}
	switch {
	case err == nil:
		return toolcontract.ProducerResult{Status: inv.status, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: inv.status == 0, EffectCertainty: certainty}, nil
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		if certainty == toolcontract.EffectNone {
			certainty = toolcontract.EffectUnknown
		}
		return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: certainty}, err
	}
	if reject := toolrejection.AsToolReject(err); reject != nil {
		if reject.Data == nil {
			reject.Data = map[string]any{}
		}
		if reject.Data["command"] == nil {
			reject.Data["command"] = inv.name()
		}
		_, _ = fmt.Fprintf(inv.stderr, "%s: %s [%s]\n", inv.name(), reject.Error(), reject.Code)
		return toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerRefused, StopCode: reject.Code, EffectCertainty: certainty}, err
	}
	var pathErr *projectpaths.PathError
	if errors.As(err, &pathErr) {
		err = wrapPathError(inv.name(), err)
		_, _ = fmt.Fprintf(inv.stderr, "%s: %s [%s]\n", inv.name(), pathErr.Error(), pathErr.Code)
		return toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerRefused, StopCode: pathErr.Code, EffectCertainty: certainty}, err
	}
	if certainty == toolcontract.EffectNone && !errors.Is(err, commandprogram.ErrConsumerClosed) && !errors.Is(err, fseffect.ErrDestinationExists) {
		certainty = toolcontract.EffectUnknown
	}
	_, _ = fmt.Fprintf(inv.stderr, "%s: %s\n", inv.name(), err.Error())
	return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: certainty}, err
}

// Binding failed before draft saves or publication. Report ordinary file
// errors using the command operand, without exposing the resolved host path.
func selectionError(operand string, err error) error {
	var pathErr *projectpaths.PathError
	if toolrejection.AsToolReject(err) != nil || errors.As(err, &pathErr) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var errno syscall.Errno
	if errors.Is(err, os.ErrNotExist) {
		errno = syscall.ENOENT
	} else if !errors.As(err, &errno) {
		return err
	}
	switch errno {
	case syscall.ENOENT, syscall.ENOTDIR, syscall.ENAMETOOLONG, syscall.ELOOP, syscall.EACCES:
		return &projectpaths.UtilityError{Operand: operand, Message: projectpaths.UtilityMessage(errno)}
	default:
		return err
	}
}

type transferDestination struct {
	operand, abs string
	directory    bool
}

func (d transferDestination) entry(source string) string {
	if d.directory {
		return filepath.Join(d.abs, filepath.Base(source))
	}
	return d.abs
}

// Capture the directory decision once, before saving any source drafts.
func (inv *invocation) sourcesAndDestination() ([]string, transferDestination, error) {
	operands := inv.operands()
	if len(operands) < 2 {
		return nil, transferDestination{}, inv.usage(inv.name(), "SOURCE ... DEST")
	}
	dest := operands[len(operands)-1]
	bound, err := inv.bindStructured(dest)
	if err != nil {
		return nil, transferDestination{}, err
	}
	info, found, err := bound.Lookup(true)
	if err != nil {
		return nil, transferDestination{}, selectionError(dest, err)
	}
	if !found {
		if err := missingFolder(bound.Resolved.Abs, dest); err != nil {
			return nil, transferDestination{}, err
		}
	}
	directory := found && info.Mode.IsDir()
	if !directory && strings.HasSuffix(dest, "/") {
		return nil, transferDestination{}, selectionError(dest, syscall.ENOENT)
	}
	if !directory && len(operands) > 2 {
		return nil, transferDestination{}, inv.usage(dest, "an existing directory for several sources")
	}
	return operands[:len(operands)-1], transferDestination{operand: dest, abs: bound.Resolved.Abs, directory: directory}, nil
}

func (inv *invocation) destinationEntry(dest transferDestination, source string) (string, error) {
	target := dest.entry(source)
	if err := inv.owners.Revisions.SaveDrafts(inv.ctx, inv.tc, target, dest.directory); err != nil {
		return "", err
	}
	return target, nil
}
