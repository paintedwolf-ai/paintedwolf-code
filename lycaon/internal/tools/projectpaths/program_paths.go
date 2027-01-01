package projectpaths

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/sourcerelations"
)

// PathError carries a catalog diagnostic without deriving control from its text.
type PathError struct {
	Code    policycode.Code
	Operand string
	// Reason says why a COMMAND_OPERAND_INVALID operand cannot be used.
	Reason       OperandReason
	Cause        error
	LimitID      string
	Maximum      int64
	Observed     int64
	Command      string
	ExpectedForm string
	ResourceUnit string
}

func (e *PathError) Error() string {
	text := fmt.Sprintf("%s: path %q", e.Code, e.Operand)
	if e.Reason != "" {
		text += ": " + string(e.Reason)
	}
	if e.Cause != nil {
		text += ": " + e.Cause.Error()
	}
	return text
}
func (e *PathError) Unwrap() error { return e.Cause }

// Facts are the facts a refusal of the operand gives its policy.
func (e *PathError) Facts() map[string]any {
	facts := map[string]any{"path": e.Operand, "command": e.Command, "expected_form": e.ExpectedForm, "limit_id": e.LimitID, "maximum": e.Maximum, "observed": e.Observed, "resource_unit": e.ResourceUnit}
	if e.Reason != "" {
		facts["operand_reason"] = string(e.Reason)
	}
	return facts
}

// BoundPath keeps root identity separate from native and display spellings.
// Resolved contains addressed coordinates; Open and MutationTarget establish
// reached identity at the effect boundary. Conversion grants no authority.
type BoundPath struct {
	Resolved      Resolved
	Null          bool
	rootIdentity  string
	rootInfo      os.FileInfo
	exactRelative string
	admitRead     func(string) error
	// reviewRead asks the person's rules about a file held open at these paths.
	reviewRead    func(...string) error
	admitEntry    func(string) error
	admitMutation func(string) (Resolved, error)
	protectLink   func(func(os.FileInfo) bool) error
	// leftOut are the files a listing passes over.
	leftOut sandbox.LeftOutFiles
	// attached refuses once the bound root is removed or moved.
	attached func() error
}

// Validate rejects a root replaced since binding. Descriptor-relative effect
// operations still recheck every component beneath this directory.
func (p BoundPath) Validate() error {
	if p.Null {
		return nil
	}
	if p.attached != nil {
		if err := p.attached(); err != nil {
			return err
		}
	}
	identity, err := directoryIdentity(p.Resolved.Root.Path)
	if err != nil {
		return err
	}
	if identity != p.rootIdentity {
		return invalidOperand(p.Resolved.DisplayPath, OperandFolderChanged)
	}
	return nil
}

// Open reads through the existing confined filesystem door, never an argv path.
func (p BoundPath) Open() (*os.File, error) {
	return p.OpenWithRoot(nil)
}

// ProgramPaths is one invocation's logical cwd. It never changes process cwd,
// mutates grants, or rewrites external argv. Each invocation has a separate value.
type ProgramPaths struct {
	boundary    *sandbox.Boundary
	context     tools.ToolContext
	cwd         BoundPath
	initial     BoundPath
	initialInfo os.FileInfo
	specs       map[string]toolcontract.CommandSpecification
	cwdInfo     os.FileInfo
	// previous is OLDPWD, the directory the last cd left.
	previous      BoundPath
	previousInfo  os.FileInfo
	hasPrevious   bool
	argumentLimit int64
	outputLimit   int64
	rootParents   map[string]struct{}
}

type catalogPathFacts struct {
	specs         map[string]toolcontract.CommandSpecification
	argumentLimit int64
	outputLimit   int64
}

var compiledProgramPathFacts = sync.OnceValues(func() (catalogPathFacts, error) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	if err != nil {
		return catalogPathFacts{}, err
	}
	facts := catalogPathFacts{specs: make(map[string]toolcontract.CommandSpecification, len(catalog.Commands))}
	for _, command := range catalog.Commands {
		facts.specs[command.Name] = command
	}
	for _, limit := range catalog.Language.Limits {
		if limit.ID == "argument_bytes" {
			facts.argumentLimit = limit.Maximum
		}
		if limit.ID == "stream_bytes" {
			facts.outputLimit = limit.Maximum
		}
	}
	if facts.argumentLimit <= 0 || facts.outputLimit <= 0 {
		return catalogPathFacts{}, errors.New("path limits missing from language contract")
	}
	return facts, nil
})

// NewProgramPaths binds the invocation directory through current path authority.
func NewProgramPaths(ctx context.Context, boundary *sandbox.Boundary, tc tools.ToolContext, cwd string) (*ProgramPaths, error) {
	facts, err := compiledProgramPathFacts()
	if err != nil {
		return nil, err
	}
	tc.Source.Roots = append([]projectroot.RootRef(nil), tc.Source.Roots...)
	p := &ProgramPaths{boundary: boundary, context: tc, specs: facts.specs, argumentLimit: facts.argumentLimit, outputLimit: facts.outputLimit, rootParents: rootParentChains(actionRootPaths(tc))}
	if cwd == "" {
		if len(tc.Source.Roots) == 0 && tc.Host.Databases != nil {
			cwd = DatabaseDir(tc)
		} else {
			cwd = "."
		}
	}
	if f := tc.Host.Databases; f != nil && cwd == "$"+f.Namespace() {
		cwd = DatabaseDir(tc)
	}
	if name, ok := strings.CutPrefix(cwd, "$"); tc.Host.DatabaseFault != nil && (DatabaseAddress(p, cwd) || ok && DatabaseAddress(p, "@"+name)) {
		return nil, databaseFault(tc.Host.DatabaseFault, cwd)
	}
	if dir, managed, err := p.DatabaseDirectory(ctx, cwd); managed {
		if err != nil {
			return nil, callCwdReject(ctx, policycode.CwdOutOfScope, cwd, err)
		}
		p.cwd, p.initial = dir, dir
		return p, nil
	}
	bindCwd := cwd
	if expanded, matched, expandErr := projectroot.ExpandVariableAddress(tc.Source.Roots, bindCwd); matched {
		if expandErr != nil {
			return nil, callCwdReject(ctx, policycode.CwdOutOfScope, cwd, expandErr)
		}
		bindCwd = expanded
	}
	bound, err := p.bind(ctx, bindCwd, false, nil, false)
	if err != nil {
		return nil, callCwdReject(ctx, policycode.CwdOutOfScope, cwd, err)
	}
	bound, info, err := p.directoryBinding(ctx, bound)
	if err != nil {
		return nil, callCwdReject(ctx, policycode.CwdNotDirectory, cwd, err)
	}
	p.cwdInfo = info
	p.cwd = bound
	p.initial = bound
	p.initialInfo = info
	return p, nil
}

// Rebind gives one admitted child the same directory with its own path grants.
func (p *ProgramPaths) Rebind(ctx context.Context, tc tools.ToolContext) (*ProgramPaths, error) {
	frame, err := NewProgramPaths(ctx, p.boundary, tc, p.initial.Resolved.Abs)
	if err != nil {
		return nil, err
	}
	// The directory and OLDPWD may come from earlier cds. Their bound
	// descriptors keep those addresses, while new child file access uses the
	// newly admitted context held by frame.
	frame.adoptDirectories(p)
	frame.cwd = frame.bindAuthority(ctx, frame.cwd, false)
	if frame.hasPrevious {
		frame.previous = frame.bindAuthority(ctx, frame.previous, false)
	}
	return frame, nil
}

// AdoptCwd retains an approved cd's directory and OLDPWD for later commands.
// The original invocation directory remains the target of a bare cd.
func (p *ProgramPaths) AdoptCwd(frame *ProgramPaths) { p.adoptDirectories(frame) }

func (p *ProgramPaths) adoptDirectories(from *ProgramPaths) {
	p.cwd, p.cwdInfo = from.cwd, from.cwdInfo
	p.previous, p.previousInfo, p.hasPrevious = from.previous, from.previousInfo, from.hasPrevious
}

// ToolContext returns the path authority bound to this program frame.
func (p *ProgramPaths) ToolContext() tools.ToolContext { return p.context }

// Boundary returns the profile boundary this program frame resolves against.
func (p *ProgramPaths) Boundary() *sandbox.Boundary { return p.boundary }

// FolderVariables returns the unexported shell variables seeded for this
// program frame and its forks.
func (p *ProgramPaths) FolderVariables() map[string]string { return FolderVariables(p.context) }

// LookupOperand reports the entry at a name before a command selects a write
// target. Only absence during a confined walk permits a fallback name.
func (p *ProgramPaths) LookupOperand(ctx context.Context, operand string) (fseffect.EntryStat, bool, error) {
	bound, err := p.Bind(ctx, operand, false)
	if err != nil {
		return fseffect.EntryStat{}, false, err
	}
	if bound.Null {
		return fseffect.EntryStat{Mode: os.ModeDevice}, true, nil
	}
	if bound.Resolved.External {
		return fseffect.EntryStat{}, false, p.commandAddressReject(surveyPathEscapeReject(p.context, p.Absolute(operand)), operand, false)
	}
	return bound.Lookup(true)
}

// Bind resolves one exact native operand. A write binding checks mutation scope
// but does not record a mutation before a complete operation actually runs.
func (p *ProgramPaths) Bind(ctx context.Context, operand string, write bool) (BoundPath, error) {
	return p.bind(ctx, operand, write, nil, true)
}

func (p *ProgramPaths) bind(ctx context.Context, operand string, write bool, observeEntry func(addressed, modelPath string), inCommand bool) (BoundPath, error) {
	if err := ctx.Err(); err != nil {
		return BoundPath{}, err
	}
	if int64(len(operand)) > p.argumentLimit {
		return BoundPath{}, pathLimit("argument_bytes", "bytes", p.argumentLimit, int64(len(operand)))
	}
	if DatabaseAddress(p, operand) {
		return BoundPath{}, DatabaseRefusal(p, operand, write)
	}
	if err := ValidateNativeOperand(operand); err != nil {
		return BoundPath{}, err
	}
	if IsNullOperand(operand) {
		return BoundPath{Null: true}, nil
	}
	if spill, ok := p.spillReference(operand); ok && !write && spillExists(spill) {
		operand = spill
	}
	addressed := operand
	if p.cwd.Resolved.Abs != "" && p.cwd.Resolved.Abs != DatabaseDir(p.context) {
		held, err := p.OpenCwd(ctx)
		if err != nil {
			return BoundPath{}, err
		}
		_ = held.Close()
		if !filepath.IsAbs(operand) {
			addressed = p.cwd.Resolved.Abs + string(filepath.Separator) + operand
		}
	}
	var resolved Resolved
	var err error
	modelPath := p.rootAddress(addressed)
	// A read binds without rules, which admitRead applies to the file that opens.
	// A version's file is written when it binds, so its rules apply here.
	var rules *sandbox.Boundary
	if _, version := sourcerelations.StoredVersionRel(p.context.Host.SessionOutputDir, modelPath); version {
		rules = p.boundary
	}
	if write {
		resolved, err = resolveMutationScope(ctx, p.boundary, p.context, modelPath)
	} else if observeEntry != nil {
		if reject := tools.ValidateAttachedRootsForAction(actionRootPaths(p.context)); reject != nil {
			return BoundPath{}, reject
		}
		observeEntry(addressed, modelPath)
		resolved, err = resolveUnderAdmittedRoots(ctx, rules, p.context, modelPath, sandbox.PathOpRead)
	} else {
		resolved, err = ResolveRead(ctx, rules, p.context, modelPath)
	}
	if err != nil {
		if inCommand {
			err = p.commandAddressReject(err, operand, write)
		}
		return BoundPath{}, err
	}
	// A read follows a project link to the file outside that a grant opens. A
	// link that is looked at as an entry stays itself.
	if !write && !resolved.External && (observeEntry == nil || strings.HasSuffix(filepath.ToSlash(operand), "/")) {
		if granted, ok, err := resolveBeyondLink(p.context, resolved.Abs, sandbox.PathOpRead); err != nil {
			return BoundPath{}, err
		} else if ok {
			resolved = granted
		}
	}
	return p.bindResolved(ctx, resolved, addressed, write)
}

func (p *ProgramPaths) bindResolved(ctx context.Context, resolved Resolved, addressed string, write bool) (BoundPath, error) {
	identity, err := directoryIdentity(resolved.Root.Path)
	if err != nil {
		return BoundPath{}, err
	}
	relative, err := exactRelativeOperand(resolved, addressed)
	if err != nil && resolved.External {
		// An outside grant anchors on canonical names, so an operand spelled
		// through a leaf symlink opens the canonical object the grant covers.
		relative, err = filepath.FromSlash(resolved.ScopeRel), nil
	}
	if err != nil {
		return BoundPath{}, err
	}
	for len(relative) > 0 && os.IsPathSeparator(relative[0]) {
		relative = relative[1:]
	}
	for strings.HasPrefix(relative, "."+string(filepath.Separator)) {
		relative = relative[2:]
	}
	resolved.Abs = resolved.Root.Path
	if relative != "." && relative != "" {
		resolved.Abs += string(filepath.Separator) + relative
	}
	rootInfo, err := os.Stat(resolved.Root.Path + string(filepath.Separator) + ".")
	if err != nil {
		return BoundPath{}, err
	}
	bound := BoundPath{Resolved: resolved, rootIdentity: identity, rootInfo: rootInfo, exactRelative: relative}
	return p.bindAuthority(ctx, bound, write), nil
}

func (p *ProgramPaths) bindAuthority(ctx context.Context, bound BoundPath, write bool) BoundPath {
	resolved := bound.Resolved
	bound.leftOut = sandbox.LeftOutFilesFrom(ctx)
	canonicalRoot := fspath.CanonicalPath(resolved.Root.Path)
	bound.protectLink = storageProtection(ctx, p.context, p.boundary, resolved)
	bound.attached = func() error {
		return p.commandAddressReject(currentRootReject(p.context, resolved.Root, resolved.Abs), resolved.Abs, write)
	}
	bound.admitRead = func(actual string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		authority, err := authorityAddressWithCanonical(resolved.Root.Path, canonicalRoot, actual)
		if err != nil {
			return err
		}
		if frame := p.context.Host.Databases; frame != nil && frame.Protects(actual) {
			return DatabasePrivateRefusal(p.context, p.boundary, resolved.DisplayPath)
		}
		if _, err := ResolveRead(ctx, p.boundary, p.context, authority); err != nil {
			return err
		}
		return AdmitAskedRead(p.context, actual)
	}
	bound.reviewRead = func(paths ...string) error { return p.context.ReviewFileReads(ctx, paths...) }
	// Entry metadata is admitted at the entry's own address: the held walk
	// enforces containment, so only read scope applies and a link is never
	// followed to decide whether its own metadata may be read.
	bound.admitEntry = func(actual string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := bound.attached(); err != nil {
			return err
		}
		scope, err := entryScopeRel(resolved.Root, canonicalRoot, actual)
		if err != nil {
			return err
		}
		if settingsoverlay.IsRecoveryRelPath(scope) || settingsoverlay.HasRecoverySegment(actual) || settingsoverlay.IsRecoveryOnlyDir(actual) {
			return &os.PathError{Op: "stat", Path: actual, Err: os.ErrNotExist}
		}
		if scope == "." || scope == "" {
			return bound.admitRead(actual)
		}
		if p.boundary == nil {
			return nil
		}
		return p.boundary.AssertReadGlobs(ctx, filepath.ToSlash(scope), p.context.ProfileID())
	}
	if write {
		bound.admitMutation = func(actual string) (Resolved, error) {
			if err := ctx.Err(); err != nil {
				return Resolved{}, err
			}
			authority, err := authorityAddressWithCanonical(resolved.Root.Path, canonicalRoot, actual)
			if err != nil {
				return Resolved{}, err
			}
			if frame := p.context.Host.Databases; frame != nil && frame.Protects(actual) {
				return Resolved{}, DatabasePrivateRefusal(p.context, p.boundary, resolved.DisplayPath)
			}
			return resolveMutationScope(ctx, p.boundary, p.context, authority)
		}
	}
	return bound
}

// Cwd reports both the addressed root and native directory without a global cwd.
func (p *ProgramPaths) Cwd() Resolved { return p.cwd.Resolved }

// HasReadScope reports whether this invocation has profile read globs.
func (p *ProgramPaths) HasReadScope(ctx context.Context) bool {
	return p.boundary.ReadScopeRestricted(ctx, p.context.ProfileID())
}

// notDirectory is the answer the system gives when it opens a file as a folder.
func notDirectory(path BoundPath) error {
	return &os.PathError{Op: "open", Path: path.Resolved.DisplayPath, Err: syscall.ENOTDIR}
}

func directoryInfo(path BoundPath) (os.FileInfo, error) {
	file, err := path.Open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, notDirectory(path)
	}
	return info, nil
}
func directoryIdentity(path string) (string, error) {
	return fspath.EntryIdentity(path + string(filepath.Separator) + ".")
}
func readRelative(path string) string {
	if path == "" {
		return "."
	}
	return filepath.FromSlash(path)
}

// NativePaths validates exact conversion operands before streaming bounded
// chunks. It grants no authority and never materializes a complete path list.
func (p *ProgramPaths) NativePaths(ctx context.Context, operands []string, nul bool, output io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var total int64
	for _, operand := range operands {
		native, err := p.nativePath(ctx, operand, nul)
		if err != nil {
			return err
		}
		total += int64(len(native)) + 1
		if total > p.outputLimit {
			return pathLimit("stream_bytes", "bytes", p.outputLimit, total)
		}
	}
	writer := newPathOutput(ctx, output, p.outputLimit)
	delimiter := "\n"
	if nul {
		delimiter = "\x00"
	}
	for _, operand := range operands {
		native, err := p.nativePath(ctx, operand, nul)
		if err != nil {
			return err
		}
		if _, err := io.WriteString(writer, native); err != nil {
			return err
		}
		if _, err := io.WriteString(writer, delimiter); err != nil {
			return err
		}
	}
	return nil
}

func (p *ProgramPaths) nativePath(ctx context.Context, operand string, nul bool) (string, error) {
	// Explicit conversion accepts addressed text, including computed values.
	spill, isSpill := p.spillReference(operand)
	if _, addressed := rootLabel(operand); addressed || isSpill {
		if isSpill {
			operand = spill
		}
		resolved, err := ResolveRead(ctx, p.boundary, p.context, operand)
		if err != nil {
			return "", err
		}
		operand = resolved.Abs
	}
	bound, err := p.Bind(ctx, operand, false)
	if err != nil {
		return "", err
	}
	if bound.Null {
		return "", invalidOperand(operand, OperandNullDevice)
	}
	if bound.Resolved.Root.ID == hostDataRootID {
		if err := p.holdConvertedSpill(bound); err != nil {
			return "", err
		}
	}
	native := bound.Resolved.Abs
	if !nul && strings.HasSuffix(native, "\n") {
		return "", invalidOperand(operand, OperandLineBreak)
	}
	if err := validateOutputPath(native, nul); err != nil {
		return "", err
	}
	return native, nil
}

func pathLimit(id, unit string, maximum, observed int64) error {
	return &PathError{Code: policycode.CommandLimitExceeded, LimitID: id, ResourceUnit: unit, Maximum: maximum, Observed: observed}
}

// OpenReader exposes a typed null input as EOF, retaining ordinary file opens.
func (p BoundPath) OpenReader() (io.ReadCloser, error) {
	if p.Null {
		return io.NopCloser(strings.NewReader("")), nil
	}
	return p.Open()
}

// TemporaryDirectory is the program temporary folder child processes receive
// as TMPDIR. Creation of individual temporary files is a separate operation.
func (p *ProgramPaths) TemporaryDirectory(ctx context.Context) (string, error) {
	if p.context.Host.SessionScratchDir == "" {
		return "", tools.ErrSessionScratchUnavailable
	}
	// Program temp is recreated if a program removed it.
	if _, err := fseffect.MkdirAll(fseffect.Location{Root: p.context.Host.SessionScratchDir, Rel: enginepaths.ProgramTempDirName}, 0o700); err != nil {
		return "", err
	}
	bound, err := p.Bind(ctx, enginepaths.ProgramTempUnder(p.context.Host.SessionScratchDir), false)
	if err != nil {
		return "", err
	}
	if _, err = directoryInfo(bound); err != nil {
		return "", err
	}
	return bound.Resolved.Abs, nil
}
