package commandprogram

import (
	"context"
	"fmt"
	"io"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// ProcessSubstitutionWriter ends a stream with either EOF or the error that
// interrupted delivery. A failed external relay must not publish a prefix.
type ProcessSubstitutionWriter interface {
	io.WriteCloser
	CloseWithError(error) error
}

// ProcessSubstitution is a typed handle to a concurrent <(list) or >(list)
// stream created during word expansion. Its Path is the virtual descriptor
// path (/dev/fd/N) used for display and unsplit word text; consumers bind
// the stream by this handle's identity, never by matching Path text.
type ProcessSubstitution struct {
	path   string
	op     string
	reader func() (io.ReadCloser, bool)
	writer func() (ProcessSubstitutionWriter, bool)
	guard  *markGuard
	pipe   *BytePipe
}

// NewProcessSubstitution constructs a typed process-substitution handle.
func NewProcessSubstitution(path, operator string, reader func() (io.ReadCloser, bool), writer func() (ProcessSubstitutionWriter, bool)) *ProcessSubstitution {
	return &ProcessSubstitution{
		path:   path,
		op:     operator,
		reader: reader,
		writer: writer,
	}
}

// Path returns the virtual descriptor path (/dev/fd/N) of the substitution.
func (p *ProcessSubstitution) Path() string {
	if p == nil {
		return ""
	}
	return p.path
}

// Operator returns "<(" or ">(".
func (p *ProcessSubstitution) Operator() string {
	if p == nil {
		return ""
	}
	return p.op
}

// IsInput reports whether the substitution is <(list).
func (p *ProcessSubstitution) IsInput() bool {
	return p != nil && p.op == "<("
}

// IsOutput reports whether the substitution is >(list).
func (p *ProcessSubstitution) IsOutput() bool {
	return p != nil && p.op == ">("
}

// OpenReader returns the consumer end of an active <(list) stream.
func (p *ProcessSubstitution) OpenReader() (io.ReadCloser, bool) {
	if p == nil || p.reader == nil {
		return nil, false
	}
	input, ok := p.reader()
	if ok && p.guard != nil {
		return newGuardedFile(input, p.guard), true
	}
	return input, ok
}

// Origins is where the content came from that an active <(list) has delivered.
func (p *ProcessSubstitution) Origins() (bool, []string) {
	if !p.IsInput() || p.pipe == nil {
		return false, nil
	}
	return p.pipe.Origins()
}

// WriteOrigins makes an active >(list) learn where the content comes from that
// the command given it writes, before each part of it arrives.
func (p *ProcessSubstitution) WriteOrigins(read func() ContentOrigins) {
	if p.IsOutput() && p.pipe != nil {
		p.pipe.setOriginSource(read)
	}
}

// OpenWriter returns the producer end of an active >(list) stream.
func (p *ProcessSubstitution) OpenWriter() (ProcessSubstitutionWriter, bool) {
	if p == nil || p.writer == nil {
		return nil, false
	}
	return p.writer()
}

// Streams carry complete bytes (BytePipe consumer end, StreamInput, ScreenedPipe
// or the typed null endpoints). Closing Input is a deliberate consumer stop,
// never producer failure. Display previews are a separate projection.
type Streams struct {
	Input   io.Reader
	Output  io.Writer
	Error   io.Writer
	readers [10]io.Reader
	writers [10]io.Writer
}

// Reader returns the input stream bound to descriptor fd (0..9).
func (s Streams) Reader(fd int) io.Reader {
	if fd < 0 || fd >= len(s.readers) {
		return NullInput()
	}
	if fd == 0 && s.Input != nil && s.writers[0] == nil {
		return s.Input
	}
	if s.readers[fd] != nil {
		return s.readers[fd]
	}
	return NullInput()
}

// SetReader binds descriptor fd (0..9) to r.
func (s *Streams) SetReader(fd int, r io.Reader) {
	if fd < 0 || fd >= len(s.readers) {
		return
	}
	s.readers[fd] = r
	s.writers[fd] = nil
	switch fd {
	case 0:
		s.Input = r
	case 1:
		s.Output = nil
	case 2:
		s.Error = nil
	}
}

// Writer returns the output stream bound to descriptor fd (0..9).
func (s Streams) Writer(fd int) io.Writer {
	if fd < 0 || fd >= len(s.writers) {
		return io.Discard
	}
	switch fd {
	case 1:
		if s.Output != nil && s.readers[1] == nil {
			return s.Output
		}
	case 2:
		if s.Error != nil && s.readers[2] == nil {
			return s.Error
		}
	}
	if s.writers[fd] != nil {
		return s.writers[fd]
	}
	return io.Discard
}

// SetWriter binds descriptor fd (0..9) to w.
func (s *Streams) SetWriter(fd int, w io.Writer) {
	if fd < 0 || fd >= len(s.writers) {
		return
	}
	s.writers[fd] = w
	s.readers[fd] = nil
	switch fd {
	case 0:
		s.Input = nil
	case 1:
		s.Output = w
	case 2:
		s.Error = w
	}
}

func (s Streams) hasReader(fd int) bool {
	if fd < 0 || fd >= len(s.readers) {
		return false
	}
	if s.readers[fd] != nil {
		return true
	}
	return fd == 0 && s.writers[0] == nil
}

func (s Streams) hasWriter(fd int) bool {
	if fd < 0 || fd >= len(s.writers) {
		return false
	}
	if s.writers[fd] != nil {
		return true
	}
	return (fd == 1 || fd == 2) && s.readers[fd] == nil
}

// RefusalReport carries owner facts to the host's existing rejection renderer.
// Diagnostic text is never a permission or effect discriminator.
type RefusalReport struct {
	Operation string
	Operand   string
	Code      policycode.Code
	Expected  string
	Span      toolcontract.SourceSpan
	Cause     error
}

type RefusalWriter func(context.Context, io.Writer, RefusalReport)

// OperationRequest is one reached simple command after expansion and before
// per-child admission. Statement is the typed plan node; its span is the
// invocation span. Argv is the complete expanded argv, command words included.
// Environment is the frame's exported NAME=value list, including assignments
// scoped to this one dispatch, sorted by name; it carries no ambient host state.
type StreamPreparation interface {
	RequiredEffects() toolcontract.CommandEffects
	CheckOutputAdmission(context.Context) error
	// InputFiles names the files that statement's own redirects feed it.
	InputFiles(statement commandsurface.NodeID) []string
	PrepareStreams(context.Context) (Streams, error)
}

type OperationRequest struct {
	// Nested starts utility operands in the directory frame handling this call.
	Nested            NestedCommand
	StreamPreparation StreamPreparation
	Wait              *ExecutionWait
	Invocation        toolcontract.OperationInvocation
	// OperationID is the catalog command name ("external" for launches); the
	// typed owner's operation identity is the owner's own fact.
	OperationID string
	Statement   commandsurface.Statement
	Argv        Fields
	Environment []string
	// UnresolvedEnvironment names exported scalars whose expansion lost a
	// reserved folder. Only consumers of a path-valued slot consult it.
	UnresolvedEnvironment []string
	// Exported is the source text of the exported variables the program set
	// before this command.
	Exported   string
	EffectMode string
	// Pipeline is what a pipe connects the command to. A command that starts
	// another hands its own position on.
	Pipeline toolcontract.PipelinePosition
	// ReviewedInputs are the InputFiles that the command's own review covers.
	ReviewedInputs []string
	// Gap is set when a native name's form has no native owner and the
	// launch would run the installed program; dispatch decides whether it may.
	Gap *toolcontract.NativeGap
	// FailureHandled reports that the program deals with this execution's exit
	// status (condition, negation, or left side of && / ||).
	FailureHandled bool
	// Process is what an external launch for this request starts with.
	Process ChildProcess
	// Check reports that a verify judges the command.
	Check bool
	// Marks are the program's; StatedSecrets names the secrets that the
	// statement states, for the commands it runs in turn.
	Marks         *SecretMarks
	StatedSecrets []string
	// Marked are the words with marks, once Argv and Environment are public.
	Marked *MarkedWords
	// Origins is where the content came from that the shell expanded into the
	// command.
	Origins ContentOrigins
}

// CheckOutputAdmission checks inherited output prerequisites without opening streams.
func (r OperationRequest) CheckOutputAdmission(ctx context.Context) error {
	if r.StreamPreparation == nil {
		return nil
	}
	return r.StreamPreparation.CheckOutputAdmission(ctx)
}

// InputFiles names the files the command's own "<" redirects open for it. A
// redirect of an enclosing group, loop or function is not the command's.
func (r OperationRequest) InputFiles() []string {
	if r.StreamPreparation == nil {
		return nil
	}
	return r.StreamPreparation.InputFiles(r.Statement.ID)
}

// Validate binds the plan node to the child invocation it is dispatched as.
func (r OperationRequest) Validate() error {
	if r.OperationID == "" || len(r.Argv) == 0 {
		return fmt.Errorf("operation request requires an operation and argv")
	}
	if r.Statement.Span != r.Invocation.Span || string(r.Statement.ID) != r.Invocation.Identity.NodeID {
		return fmt.Errorf("operation request node differs from its child invocation")
	}
	return nil
}

// OperationDispatcher binds an offered operation and invokes its existing owner.
// Implementations must perform admission per child, not reuse an outer permit.
type OperationDispatcher interface {
	Invoke(context.Context, OperationRequest, Streams) (toolcontract.ProducerResult, error)
}

// ExpansionScope is the evaluator-visible state expansion may read. The
// evaluator owns and mutates it; expansion records no status and assigns only
// through ${name=word}, ${name:=word} and (( )) arithmetic in the frame.
// Variables is the invocation-local implementation.
type ExpansionScope interface {
	Variable(name string) (value string, set bool)
	// VariableElementKeys returns the sorted indexes of an indexed array, or nil.
	VariableElementKeys(name string) []int64
	// MissingFolder returns a lost reserved folder name for the indexed
	// value. ElementFolders is its ordered projection for array expansion.
	MissingFolder(name string, index int64) string
	ElementFolders(name string) []string
	// ProgramName is $0, the program or sourced unit identity.
	ProgramName() string
	// Positional borrows immutable values from the invocation frame.
	Positional() []string
	LastStatus() int
	LastBackground() (job string, set bool)
}

// Expander expands one reached word under the scope. Substitutions dispatch
// through the evaluator; expanded data is never reparsed as program text.
type Expander interface {
	// ExpandFields applies parameters, substitutions, field splitting and pathname expansion.
	ExpandFields(context.Context, ExpansionScope, commandsurface.DeferredWord) (Fields, error)
	// ExpandScalar yields one value without splitting or pathname expansion.
	ExpandScalar(context.Context, ExpansionScope, commandsurface.DeferredWord) (string, error)
	// ExpandPattern keeps quoted fragments literal for glob and ERE matching.
	ExpandPattern(context.Context, ExpansionScope, commandsurface.DeferredWord) (PredicateValue, error)
	// ExpandDocument yields a here-document body (literal when its delimiter
	// is quoted, otherwise parameters and substitutions without splitting) or
	// a here-string's expanded word with a trailing LF.
	ExpandDocument(context.Context, ExpansionScope, commandsurface.ProgramRedirect) (string, error)
}

// SubstitutionRequest is one reached $() or backtick unit. Depth counts the
// enclosing substitutions, starting at one for an outermost unit.
type SubstitutionRequest struct {
	Unit  commandsurface.SubstitutionPart
	Depth int
}

// Substitution evaluates a reached unit through the evaluator's own admission,
// dispatch and receipts, as a distinct child execution in an isolated frame.
// Stdout receives the unit's complete output and refuses bytes past the
// substitution ceiling. The implementation retains each ordinary status (the
// last one is $? for an assignment-only command) and latches host stops; ctx
// carries the substitution depth into nested expansion and must be passed on.
type Substitution interface {
	Substitute(ctx context.Context, scope ExpansionScope, request SubstitutionRequest, stdout io.Writer) (toolcontract.ProducerResult, error)
}

// NestedCommand runs a command operand of a native utility (env's COMMAND)
// as its own child execution of the parent request, with exactly the given
// environment. The implementer allocates the child identity and receipt and
// dispatches through the same admission as any reached command.
type NestedCommand interface {
	RunNested(ctx context.Context, parent OperationRequest, argv Fields, environment map[string]string, streams Streams) (toolcontract.ProducerResult, error)
}

// ExecutionRecorder records an execution the evaluator runs itself before any
// descendant is dispatched, and settles it with its record once.
// ReachNode records that a run came to a statement or a part of one. An
// execution does not show it: a branch or a loop has none, and one is prepared
// before the files around its statement are open.
type ExecutionRecorder interface {
	ReachNode(context.Context, commandsurface.NodeID) error
	BeginExecution(context.Context, toolcontract.OperationInvocation, string) error
	SettleExecution(context.Context, toolcontract.OperationInvocation, ChildRecord) error
}

// ProgramRecorder is the receipt owner's port (invocation.SQLRecorder): one
// parent program, a prepared child per dynamic execution, once-only settlements.
type ProgramRecorder interface {
	BeginProgram(context.Context, toolcontract.ProgramStart) error
	PrepareChild(context.Context, toolcontract.ProgramChildStart) error
	SettleChild(context.Context, string, toolcontract.ProgramChildSettlement) error
	SettleProgram(context.Context, string, toolcontract.ProgramSettlement) error
}

// OutputDestination is one reached output redirection after target expansion.
type OutputDestination struct {
	RequestedWriteRoots []string
	Invocation          toolcontract.OperationInvocation
	Redirect            commandsurface.ProgramRedirect
	Target              Field
	// Edits is set when the output is an edit of the text in the same file, so
	// that it keeps what the edit does not touch.
	Edits bool
	// Check reports that a verify judges the command that writes there.
	Check bool
	// FailureHandled reports that the program deals with this execution's exit
	// status (condition, negation, or left side of && / ||).
	FailureHandled bool
	// Marks turns the program's marks in the staged text into their secrets.
	Marks *SecretMarks
}

// OutputPublication opens a redirect destination through its owner. Bytes are
// staged and stay invisible until Publish; nothing is published implicitly.
type OutputPublication interface {
	Open(context.Context, OutputDestination) (StagedOutput, error)
}

// OutputPreflight checks an expanded destination before the producer starts.
type OutputPreflight interface {
	CheckOutput(context.Context, OutputDestination) error
}

// StagedOutput receives a stage's bytes. Publish rechecks the owner's revision
// and authority; Abandon discards staged bytes. Exactly one of them settles it.
type StagedOutput interface {
	io.Writer
	Publish(context.Context) (OutputPublished, error)
	Abandon(context.Context) error
}

// OutputPublished carries the owner's accepted and published revisions. Beside
// an error it says that the output had been accepted before.
type OutputPublished struct {
	AcceptedRevision  string
	PublishedRevision string
	// Appended says that the file keeps its earlier content before the output.
	Appended bool
}

// CapturedSource is an execution input, not model-observation evidence.
// LoadSourceUnit bytes require a live parsed-program or execution-snapshot lease.
type CapturedSource struct {
	Pin   toolcontract.SourcePin
	Bytes []byte
	// Origins is where the text came from.
	Origins ContentOrigins
}

// SourceCaptureRequest binds source representation and a pre-materialization ceiling.
// The source implementation must enforce MaximumBytes before reading the full unit.
type SourceCaptureRequest struct {
	Path           Field
	MaximumBytes   int64
	Representation toolcontract.SourceRepresentation
}

type SourceCapture interface {
	Capture(context.Context, toolcontract.OperationInvocation, SourceCaptureRequest) (CapturedSource, error)
}

// SourceUnitRegistrar records a reached sourced unit's pin, bytes and static
// nodes before its statements run so child executions validate against the
// retained program.
type SourceUnitRegistrar interface {
	RegisterSourceUnit(context.Context, toolcontract.OperationInvocation, CapturedSource, commandsurface.ProgramSnapshot) error
}

// ProgressAdmission invokes the existing progress owner. Its outcome is recorded
// independently; successful progress never authorizes a program child effect.
type ProgressAdmission interface {
	AdmitProgress(context.Context, toolcontract.OperationInvocation) (toolcontract.ProducerResult, error)
}

// ProgramSupervision is implemented at the existing process supervision boundary.
// It settles one aggregate and preserves already-settled child owner facts.
// StartJob supervises a statement-trailing & job: run receives the job's own
// lifetime context, its registry handle and the bounded output streams the
// supervisor owns for it; cwd and environment are already captured. The job's
// record of statement starts stays readable while it runs and after its end.
type ProgramSupervision interface {
	RunProgram(context.Context, toolcontract.OperationInvocation, func(context.Context) (toolcontract.ProducerResult, error)) (toolcontract.ProducerResult, error)
	StartJob(context.Context, toolcontract.OperationInvocation, *StatementStarts, func(context.Context, string, Streams) (toolcontract.ProducerResult, error)) (StartedJob, error)
}

// StartedJob names one & job in the shell's and the host's address spaces.
type StartedJob struct {
	// ID is the numeric job ID $! expands to; wait and kill resolve it.
	ID string
	// Handle is the session registry handle receipts, command_output and Den address.
	Handle string
	// Accepted reports that supervision accepted the job, even if the caller's
	// context was canceled right after.
	Accepted bool
}

// Dispatch reaches operation owners and confined launch from one directory
// frame. Fork captures the frame's current directory for an isolated frame
// (parentheses, substitutions, pipeline stages, background jobs); cd inside the
// fork never reaches the parent. Release returns the fork's capture.
type Dispatch interface {
	Files() FrameFiles
	Invoke(context.Context, OperationRequest, Streams) (CallOutcome, error)
	Launch(context.Context, OperationRequest, Streams) (CallOutcome, error)
	Fork(context.Context) (Dispatch, func(), error)
	InvokeEvaluator(context.Context, OperationRequest, Streams, func(context.Context, Streams) (toolcontract.ProducerResult, error)) (CallOutcome, error)
}

// OperandRouting resolves commands whose implementation depends on an
// expanded operand before native binding and launch resource admission.
type OperandRouting interface {
	DeviceOperand(toolcontract.CommandSpecification, Fields) bool
}

// NativeGaps is implemented by a Dispatch that can run a native name's
// unsupported form as the installed program, recorded as a native gap.
type NativeGaps interface {
	GapLaunchable(OperationRequest) bool
}

// FrameFiles binds evaluator file operations to the dispatcher's own directory.
// Globs follow cd. FileIO captures the directory when a statement prepares its
// descriptors, so an open destination stays put even if the statement moves.
type FrameFiles struct {
	FileIO
	Globs      commandsurface.GlobFiles
	Predicates PredicateFiles
}

// FileIO captures scripts and opens redirected streams.
type FileIO struct {
	Input       InputRedirection
	Publication OutputPublication
	Sources     SourceCapture
}

// InputDestination is one reached `<` redirection after target expansion.
type InputDestination struct {
	Invocation toolcontract.OperationInvocation
	// Statement is the command, group or loop the redirect stands at.
	Statement commandsurface.NodeID
	Redirect  commandsurface.ProgramRedirect
	Target    Field
	// Reader is the one command the shell gives this input to, and
	// ReaderStreams what its own redirects do. A group, loop or function
	// leaves Reader empty.
	Reader        Fields
	ReaderStreams toolcontract.CommandEffects
	// Use is what that command declares; the dispatcher fills it in.
	Use toolcontract.ReadUse
}

// InputRedirection opens a `<` operand through the read owner. The returned
// stream is stdin for one statement; closing it is a consumer stop.
type InputRedirection interface {
	OpenInput(context.Context, InputDestination) (io.ReadCloser, error)
}

// ResultProjection delegates remaining obligations to workflow/grounding
// authority. The evaluator cannot clear obligations by interpreting stdout.
type ResultProjection interface {
	ProjectResult(context.Context, toolcontract.OperationInvocation, toolcontract.ProducerResult) error
}
