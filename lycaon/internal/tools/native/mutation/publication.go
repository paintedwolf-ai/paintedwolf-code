package mutation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// Publication is one program's redirect owner: commandprogram.OutputPublication
// for >, >>, 2>, &> and &>>, and commandprogram.InputRedirection for <. Output
// destinations are captured when opened, before their producer starts; bytes
// are staged outside the destination and published only through the pinned
// write door at that capture. Nothing is truncated early and nothing reruns.
type Publication struct {
	// Direct destinations take their input from the operation itself. Shell redirects track each contributing stream.
	Direct     bool
	Owners     *Owners
	Program    Program
	Tools      tools.ToolContext
	Admission  tools.CommandOutputAdmission
	ReviewRoot RedirectRootReview
	ReviewRead RedirectReadReview
}

var (
	_ commandprogram.OutputPublication = (*Publication)(nil)
	_ commandprogram.InputRedirection  = (*Publication)(nil)
	_ commandprogram.SourceCapture     = (*Publication)(nil)
)

func (p *Publication) CheckOutput(ctx context.Context, destination commandprogram.OutputDestination) error {
	if err := projectpaths.RequireDevicePath(p.Program.Paths, projectpaths.PhysicalTarget(destination.Target, true)); err != nil {
		return redirectError(destination.Redirect.Operator, destination.Target, err)
	}
	if p.Admission.Check == nil {
		return nil
	}
	bound, err := p.Program.Paths.Bind(ctx, destination.Target.Value, true)
	if err == nil && !bound.Null && !bound.Resolved.External {
		return p.Admission.Check(ctx, destination, outputTarget(destination, bound))
	}
	return nil
}

func outputTarget(destination commandprogram.OutputDestination, bound projectpaths.BoundPath) tools.CommandOutputTarget {
	target := tools.CommandOutputTarget{Path: bound.Resolved.Abs, DisplayPath: bound.Resolved.DisplayPath}
	if target.DisplayPath == "" {
		target.DisplayPath = destination.Target.Value
	}
	if !bound.Resolved.External {
		target.AttachedRootID = bound.Resolved.Root.ID
	}
	return target
}

// Open captures one output destination. The null device is a typed sink that
// publishes nothing and touches no file.
func (p *Publication) Open(ctx context.Context, destination commandprogram.OutputDestination) (commandprogram.StagedOutput, error) {
	if err := projectpaths.RequireDevicePath(p.Program.Paths, projectpaths.PhysicalTarget(destination.Target, true)); err != nil {
		return nil, redirectError(destination.Redirect.Operator, destination.Target, err)
	}
	bound, tc, err := p.bindOutput(ctx, destination)
	if err != nil {
		return nil, redirectError(destination.Redirect.Operator, destination.Target, err)
	}
	if bound.Null {
		return &nullStage{}, nil
	}
	if p.Admission.Begin == nil {
		return nil, errors.New("redirect publication admission required")
	}
	admitted := outputTarget(destination, bound)
	admitted.Approved, admitted.Approval = tc.Files.ApprovedFileAccess, tc.Files.OutputApproval
	admission, err := p.Admission.Begin(ctx, destination, admitted)
	if err != nil {
		return nil, err
	}
	target, err := p.Owners.captureDestination(ctx, tc, destination.Invocation.Identity.ExecutionID, bound.Resolved.Abs, destination.Target.Value)
	if err != nil {
		err = errors.Join(err, admission.Abandon(ctx, err))
		return nil, redirectError(destination.Redirect.Operator, destination.Target, err)
	}
	target.append = strings.HasSuffix(destination.Redirect.Operator, ">>")
	if p.Owners.Admission == nil {
		err := errors.New("redirect staging admission required")
		err = errors.Join(err, admission.Abandon(ctx, err))
		return nil, err
	}
	maximum := p.Owners.limit("stream_bytes")
	// One release slot per admitted MiB bounds retained lease metadata.
	slots := 1 + (maximum-1)/(1<<20)
	releaseState := func() {}
	if memory := p.Owners.Revisions.Memory; memory != nil {
		releaseState, err = memory.ReserveProgramState(ctx, 512+128*slots)
		if err != nil {
			err = errors.Join(err, admission.Abandon(ctx, err))
			return nil, redirectError(destination.Redirect.Operator, destination.Target, err)
		}
	}
	spool, err := scratch.NewByteSpool()
	if err != nil {
		releaseState()
		err = errors.Join(err, admission.Abandon(ctx, err))
		return nil, redirectError(destination.Redirect.Operator, destination.Target, err)
	}
	return &fileStage{owners: p.Owners, direct: p.Direct, edits: destination.Edits, target: target, admission: admission, operator: destination.Redirect.Operator, field: destination.Target, marks: destination.Marks, tools: tc,
		spool: spool, ctx: ctx, maximum: maximum, room: tooloutput.NewSpillRoom(ctx, p.Owners.Admission), releaseState: releaseState}, nil
}

// OpenInput serves a < operand from its pinned published-disk capture. The
// pin is recorded first.
func (p *Publication) OpenInput(ctx context.Context, destination commandprogram.InputDestination) (io.ReadCloser, error) {
	if err := projectpaths.RequireDevicePath(p.Program.Paths, projectpaths.PhysicalTarget(destination.Target, false)); err != nil {
		return nil, redirectError(destination.Redirect.Operator, destination.Target, err)
	}
	var bound projectpaths.BoundPath
	var tc tools.ToolContext
	var err error
	if files, ok := tools.ReviewedInput(ctx, destination.Statement, destination.Target.Value); ok {
		bound, tc, err = p.bindReviewedInput(ctx, files, destination.Target.Value)
	} else {
		bound, tc, err = p.bindInput(ctx, destination.Redirect.Operator, destination.Target.Value, destination.Invocation.SourceUnitID+"/"+string(destination.Statement), destination.Use)
	}
	if err != nil {
		return nil, redirectError(destination.Redirect.Operator, destination.Target, err)
	}
	if bound.Null {
		return commandprogram.NullInput(), nil
	}
	source, err := p.Owners.Revisions.OpenNamedStream(ctx, tc, bound.Resolved.Abs, 0)
	if err != nil {
		return nil, redirectError(destination.Redirect.Operator, destination.Target, err)
	}
	if err := p.Owners.Pins.AppendRevisionPin(ctx, destination.Invocation.Identity.ExecutionID, source.Revision); err != nil {
		_ = source.Reader.Close()
		return nil, redirectError(destination.Redirect.Operator, destination.Target, err)
	}
	return source.Reader, nil
}

// Capture pins one source script from its accepted document or published disk.
func (p *Publication) Capture(ctx context.Context, inv toolcontract.OperationInvocation, request commandprogram.SourceCaptureRequest) (commandprogram.CapturedSource, error) {
	if err := projectpaths.RequireDevicePath(p.Program.Paths, projectpaths.PhysicalTarget(request.Path, false)); err != nil {
		return commandprogram.CapturedSource{}, wrapPathError("source", err)
	}
	bound, tc, err := p.bindInput(ctx, "source", request.Path.Value, "", toolcontract.ReadUse{})
	if err != nil {
		return commandprogram.CapturedSource{}, wrapPathError("source", err)
	}
	if bound.Null {
		sum := sha256.Sum256(nil)
		return commandprogram.CapturedSource{
			Pin: toolcontract.SourcePin{
				SourceID:       "/dev/null",
				Revision:       "null",
				Representation: request.Representation,
				SHA256:         hex.EncodeToString(sum[:]),
			},
		}, nil
	}
	source, err := p.Owners.Revisions.CaptureSource(ctx, tc, bound.Resolved.Abs)
	if err != nil {
		return commandprogram.CapturedSource{}, wrapPathError("source", err)
	}
	if err := p.Owners.Pins.AppendRevisionPin(ctx, inv.Identity.ExecutionID, source.Revision); err != nil {
		return commandprogram.CapturedSource{}, wrapPathError("source", err)
	}
	data := []byte(source.Content)
	sum := sha256.Sum256(data)
	rev := source.Revision.Identity()
	if rev == "" {
		rev = hex.EncodeToString(sum[:])
	}
	return commandprogram.CapturedSource{
		Pin: toolcontract.SourcePin{
			SourceID:       bound.Resolved.DisplayPath,
			Revision:       rev,
			Representation: request.Representation,
			SHA256:         hex.EncodeToString(sum[:]),
			StartByte:      0,
			EndByte:        int64(len(data)),
		},
		Bytes: data,
	}, nil
}

func redirectError(operator string, target commandprogram.Field, err error) error {
	if err == nil {
		return nil
	}
	err = tools.CommandResourceRejection(err)
	cmd := "redirect"
	if operator != "" {
		cmd = "redirect " + operator
	}
	err = wrapPathError(cmd, err)
	if reject := toolrejection.AsToolReject(err); reject != nil {
		if reject.Data == nil {
			reject.Data = map[string]any{}
		}
		reject.Data["command"] = cmd
		reject.Data["word"] = target.Value
		reject.Data["source_start_byte"] = target.Span.StartByte
		reject.Data["source_end_byte"] = target.Span.EndByte
		reject.Data["source_line"] = target.Span.Line
		reject.Data["source_column"] = target.Span.Column
	}
	return err
}

func wrapPathError(command string, err error) error {
	var pathErr *projectpaths.PathError
	if errors.As(err, &pathErr) && toolrejection.AsToolReject(err) == nil {
		facts := pathErr.Facts()
		facts["command"], facts["word"] = command, pathErr.Operand
		return errors.Join(err, &toolrejection.ToolReject{Code: pathErr.Code, Data: facts})
	}
	return err
}

// pinnedTarget is a destination captured before any bytes are prepared for it.
type pinnedTarget struct {
	abs    string
	pin    toolcontract.ExecutionRevision
	append bool
	// mode is the permission a created file gets; zero is the ordinary mode.
	mode os.FileMode
}

// captureDestination pins abs, which the program wrote as operand. A new file
// needs an existing folder, as in a shell.
func (o *Owners) captureDestination(ctx context.Context, tc tools.ToolContext, executionID, abs, operand string) (pinnedTarget, error) {
	if err := missingFolder(abs, operand); err != nil {
		return pinnedTarget{}, err
	}
	return o.pinDestination(ctx, tc, executionID, abs)
}

// missingFolder names the first folder above abs that does not exist, spelled
// as the operand spells it.
func missingFolder(abs, operand string) error {
	missing := abs
	for dir := filepath.Dir(abs); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			break
		}
		missing = dir
	}
	if missing == abs {
		return nil
	}
	return &projectpaths.UtilityError{Operand: ancestorDisplay(missing, abs, operand), Message: projectpaths.UtilityMessage(syscall.ENOENT)}
}

// pinDestination pins abs and appends the pin at the execution's next
// position, whatever its other owners captured before it. A patch pins this way
// because it makes the folders of the files it adds.
func (o *Owners) pinDestination(ctx context.Context, tc tools.ToolContext, executionID, abs string) (pinnedTarget, error) {
	pin, err := o.Revisions.CaptureDestination(ctx, tc, abs)
	if err != nil {
		return pinnedTarget{}, err
	}
	if err := o.Pins.AppendRevisionPin(ctx, executionID, pin); err != nil {
		return pinnedTarget{}, err
	}
	return pinnedTarget{abs: abs, pin: pin}, nil
}

// publish lands content byte for byte at the captured revision through the
// shared write operation. A moved destination is COMMAND_REVISION_CONFLICT;
// nothing is refreshed or retried.
func (o *Owners) publish(ctx context.Context, tc tools.ToolContext, target pinnedTarget, content []byte, change evidence.FileChange) (native.WriteResult, error) {
	appendBytes := target.append && target.pin.Mode != toolcontract.AbsentRevision
	return o.applyWrite(ctx, tc, native.WriteInput{Path: target.abs, Exact: true, Replaces: !appendBytes, Bytes: content, Append: appendBytes, Memory: o.Revisions.Memory, Admission: native.WriteExecutionPinned, Destination: target.pin, Mode: target.mode}, &change)
}

func (o *Owners) applyWrite(ctx context.Context, tc tools.ToolContext, input native.WriteInput, origin *evidence.FileChange) (native.WriteResult, error) {
	var record func(...evidence.FileChange)
	if origin != nil {
		origin.Path = input.Path
		if input.Append {
			origin.Kind = evidence.FileJoined
		}
		var err error
		record, err = evidence.BeginFileChanges(ctx, *origin)
		if err != nil {
			return native.WriteResult{}, err
		}
	}
	result, err := o.Operations.Write.Apply(ctx, input, tc)
	if record != nil && (result.Accepted || result.Saved) {
		record(*origin)
	}
	if err == nil && o.ManagedTemps != nil {
		o.ManagedTemps.Record(ctx, tc, o.Revisions, input.Path)
	}
	return result, err
}

// fileStage holds one destination's bytes until the evaluator publishes or
// abandons them. Staging is bounded by stream_bytes and never touches the file.
type fileStage struct {
	direct bool
	edits  bool
	// marks stand for the secrets whose values the text receives.
	marks     *commandprogram.SecretMarks
	tools     tools.ToolContext
	owners    *Owners
	target    pinnedTarget
	operator  string
	field     commandprogram.Field
	admission tools.CommandOutputWrite

	mu           sync.Mutex
	spool        *scratch.ByteSpool
	ctx          context.Context
	maximum      int64
	size         int64
	room         *tooloutput.Room
	releaseState func()
	settled      bool
}

func (s *fileStage) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.settled {
		return 0, io.ErrClosedPipe
	}
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	if int64(len(b)) > s.maximum-s.size {
		return 0, tools.CommandLimitExceeded("stream_bytes", s.maximum, s.size+int64(len(b)))
	}
	if err := s.room.Grow(s.size + int64(len(b))); err != nil {
		return 0, tools.CommandResourceRejection(err)
	}
	n, err := s.spool.Write(b)
	s.size += int64(n)
	return n, err
}

func (s *fileStage) Publish(ctx context.Context) (commandprogram.OutputPublished, error) {
	s.mu.Lock()
	if s.settled {
		s.mu.Unlock()
		return commandprogram.OutputPublished{}, io.ErrClosedPipe
	}
	s.settled = true
	reader, err := s.spool.Reader()
	s.mu.Unlock()
	defer s.close()
	if err != nil {
		return commandprogram.OutputPublished{}, errors.Join(err, s.admission.Abandon(ctx, err))
	}
	if s.marks.Used() {
		held, err := s.marks.Held(reader)
		if err != nil {
			return commandprogram.OutputPublished{}, errors.Join(err, s.admission.Abandon(ctx, err))
		}
		if held {
			published, err := s.publishSecretText(ctx)
			return published, redirectError(s.operator, s.field, err)
		}
		if reader, err = s.spool.Reader(); err != nil {
			return commandprogram.OutputPublished{}, errors.Join(err, s.admission.Abandon(ctx, err))
		}
	}
	published, err := s.admission.Publish(ctx, func(ctx context.Context, tc tools.ToolContext) (commandprogram.OutputPublished, error) {
		appendBytes := s.target.append && s.target.pin.Mode != toolcontract.AbsentRevision
		var origin *evidence.FileChange
		if s.direct {
			origin = &evidence.FileChange{Kind: evidence.FileJoined, Program: true}
		}
		result, err := s.owners.applyWrite(ctx, tc, native.WriteInput{Path: s.target.abs, Exact: true, Replaces: !appendBytes && !s.edits, Source: reader, SourceBytes: s.size, Append: appendBytes, Memory: s.owners.Revisions.Memory, Admission: native.WriteExecutionPinned, Destination: s.target.pin}, origin)
		published := commandprogram.OutputPublished{PublishedRevision: result.PublishedSHA256}
		if result.AcceptedRevision > 0 {
			published.AcceptedRevision = strconv.FormatInt(result.AcceptedRevision, 10)
		}
		published.Appended = appendBytes && (err == nil || published != commandprogram.OutputPublished{})
		return published, err
	})
	return published, redirectError(s.operator, s.field, err)
}

func (s *fileStage) Abandon(ctx context.Context) error {
	s.mu.Lock()
	if s.settled {
		s.mu.Unlock()
		return nil
	}
	s.settled = true
	s.mu.Unlock()
	s.close()
	return s.admission.Abandon(ctx, nil)
}

func (s *fileStage) close() {
	_ = s.spool.Close()
	if s.room != nil {
		s.room.Close()
	}
	s.releaseState()
}

// nullStage is the virtual null device: writes are discarded, nothing publishes.
type nullStage struct{}

func (*nullStage) Write(b []byte) (int, error) { return len(b), nil }
func (*nullStage) Publish(context.Context) (commandprogram.OutputPublished, error) {
	return commandprogram.OutputPublished{}, nil
}
func (*nullStage) Abandon(context.Context) error { return nil }
