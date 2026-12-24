// Package toolreach reports what a reader can call on a frozen model request.
package toolreach

import (
	"context"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hostsyntax"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

type requestContextKey struct{}

// WithRequest attaches the frozen model request to ctx.
func WithRequest(ctx context.Context, request Request) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, requestContextKey{}, request)
}

// FromContext reads the frozen model request from ctx; an absent value reaches nothing.
func FromContext(ctx context.Context) Request {
	if ctx == nil {
		return Request{}
	}
	request, _ := ctx.Value(requestContextKey{}).(Request)
	return request
}

// LoaderTool loads a deferred schema onto the next model request.
const LoaderTool = "request_tools"

// ProgramTool runs native programs.
const ProgramTool = "command"

// ReadTool reads a file the host can reach.
const ReadTool = "read"

// Status classifies how a tool can enter the reader's next call.
type Status uint8

const (
	Absent Status = iota
	// Callable means the tool's schema is offered on this request.
	Callable
	// Loadable means the plan defers the tool and the loader is offered on this request.
	Loadable
)

// Request is one frozen model request; the zero value reaches nothing.
type Request struct {
	offered        []string
	plan           toolsurface.Plan
	programs       Programs
	programModes   ProgramModes
	schemas        map[string]map[string]any
	outputAreaSet  bool
	hasOutputArea  bool
	scratchAreaSet bool
	hasScratchArea bool
	known          bool
}

// Programs reports whether a request's profile and surface admit a native command.
type Programs func(name string) bool

// ProgramModes reports whether a request's profile and surface admit a catalog command mode.
type ProgramModes func(name, mode string) bool

// Freeze captures the tool names offered on a request and its availability plan.
func Freeze(offered []string, plan toolsurface.Plan) Request {
	return Request{offered: slices.Clone(offered), plan: plan, known: true}
}

// Offered freezes a request that defers nothing.
func Offered(names []string) Request { return Freeze(names, toolsurface.Plan{}) }

// WithPrograms attaches a frozen program predicate to the request.
func (r Request) WithPrograms(programs Programs) Request {
	r.programs = programs
	return r
}

// WithProgramTable attaches a frozen program and effect-mode admission table to the request.
func (r Request) WithProgramTable(table *ProgramTable) Request {
	if table == nil {
		r.programs = nil
		r.programModes = nil
		return r
	}
	r.programs = table.Program
	r.programModes = table.Mode
	return r
}

// WithSchemas attaches projected argument schemas for callable or loadable tools.
func (r Request) WithSchemas(schemas map[string]map[string]any) Request {
	r.schemas = schemas
	return r
}

// ToolSchema returns the projected argument schema recorded for tool.
func (r Request) ToolSchema(tool string) (map[string]any, bool) {
	if r.schemas == nil {
		return nil, false
	}
	s, ok := r.schemas[tool]
	return s, ok && s != nil
}

// AcceptsField reports whether tool is reachable and its projected schema admits dottedPath.
func (r Request) AcceptsField(tool, dottedPath string) bool {
	if r.Status(tool) == Absent {
		return false
	}
	schema, ok := r.ToolSchema(tool)
	return ok && toolschema.SchemaAcceptsField(schema, dottedPath)
}

// AcceptsStringValue reports whether tool's projected schema admits dottedPath
// with value; a string field without enum or const admits any value.
func (r Request) AcceptsStringValue(tool, dottedPath, value string) bool {
	if r.Status(tool) == Absent {
		return false
	}
	schema, ok := r.ToolSchema(tool)
	return ok && toolschema.SchemaAdmitsStringValue(schema, dottedPath, value)
}

// AcceptsEnumValue reports whether tool's projected schema declares dottedPath
// with an enum or const that admits value.
func (r Request) AcceptsEnumValue(tool, dottedPath, value string) bool {
	if r.Status(tool) == Absent {
		return false
	}
	schema, ok := r.ToolSchema(tool)
	return ok && toolschema.SchemaAcceptsEnumValue(schema, dottedPath, value)
}

// AskUserAcceptsSecret reports whether ask_user is reachable and its projected
// schema can request a secret response.
func (r Request) AskUserAcceptsSecret() bool {
	if r.Status("ask_user") == Absent {
		return false
	}
	schema, ok := r.ToolSchema("ask_user")
	return ok && toolschema.AskUserAcceptsSecret(schema)
}

// Program reports whether a native program can enter the reader's next call.
func (r Request) Program(name string) bool {
	return r.Status(ProgramTool) != Absent && r.programs != nil && r.programs(name)
}

type fileReaderCommandMode struct {
	command string
	mode    string
}

var loadCatalogFileReaderModes = sync.OnceValue(func() []fileReaderCommandMode {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	if err != nil {
		return nil
	}
	readOnly, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	if err != nil {
		return nil
	}
	// Derive file-content reader modes strictly from each command mode's
	// declared DeliversFileContent capability and pure read-only effect set.
	// Hash/type-only commands (sha256sum, file), metadata commands (ls, stat,
	// wc), directory walks (find, tree), and mutating modes (yq -i, sed -i)
	// declare DeliversFileContent=false and are excluded without exception lists.
	var out []fileReaderCommandMode
	for _, spec := range catalog.Commands {
		for _, eff := range spec.Effects {
			if !eff.DeliversFileContent || !slices.Contains(eff.Requires, "read") {
				continue
			}
			compiled, err := eff.CommandEffects(nil)
			if err != nil || compiled != readOnly {
				continue
			}
			out = append(out, fileReaderCommandMode{command: spec.Name, mode: eff.Mode})
		}
	}
	return out
})

// CommandReadsFiles reports whether a callable command admits at least one
// catalog-derived file-reading operation in its read-only mode.
func (r Request) CommandReadsFiles() bool {
	if r.Status(ProgramTool) != Callable {
		return false
	}
	for _, reader := range loadCatalogFileReaderModes() {
		if r.ProgramMode(reader.command, reader.mode) {
			return true
		}
	}
	return false
}

// Known reports whether this value describes an actual request.
func (r Request) Known() bool { return r.known }

// OfferedNames returns the frozen schema names.
func (r Request) OfferedNames() []string { return slices.Clone(r.offered) }

// Plan returns the frozen availability plan.
func (r Request) Plan() toolsurface.Plan { return r.plan }

// Status classifies one tool on this request.
func (r Request) Status(tool string) Status {
	if !r.known {
		return Absent
	}
	if slices.Contains(r.offered, tool) {
		return Callable
	}
	if r.plan.Deferred(tool) && slices.Contains(r.offered, LoaderTool) {
		if schema, ok := r.ToolSchema(LoaderTool); !ok || toolschema.SchemaAdmitsStringValue(schema, "need", tool) {
			return Loadable
		}
	}
	return Absent
}

// Call is one call offered for submission.
type Call struct {
	Tool string         `json:"tool"`
	Args map[string]any `json:"args,omitempty"`
	// Partial means the reader supplies the remaining arguments.
	Partial bool `json:"partial,omitempty"`
	// Program names the native program a command call runs.
	Program string `json:"program,omitempty"`
	words   []string
	probe   []string
}

// WithProbe sets the invocation reach checks in place of the shown words, for a
// call whose words carry placeholders the reader replaces.
func (c Call) WithProbe(words ...string) Call {
	c.probe = slices.Clone(words)
	return c
}

// ProgramCall builds a command call that runs one native program invocation.
func ProgramCall(words ...string) Call {
	return Call{
		Tool:    ProgramTool,
		Program: words[0],
		Args:    map[string]any{ProgramTool: hostsyntax.ShellCommand(words...).String()},
		words:   slices.Clone(words),
	}
}

// hostOperand is a host-quoted database word: one double-quoted word whose
// only expansion is the leading namespace variable.
var hostOperand = regexp.MustCompile(`^"\$[A-Za-z_][A-Za-z0-9_]*/(?:\\.|[^"\\$\x60])+"$`)

// ProgramCallWithOperands is ProgramCall with host-quoted operands at the given
// word positions, shown verbatim so their variable expands. It reports false
// when such a word is not a single host-quoted operand.
func ProgramCallWithOperands(words []string, operands []int) (Call, bool) {
	call := ProgramCall(words...)
	if len(operands) == 0 {
		return call, true
	}
	quoted := make([]string, len(words))
	for i, word := range words {
		quoted[i] = hostsyntax.ShellWord(word).String()
	}
	for _, i := range operands {
		if i < 1 || i >= len(words) || !hostOperand.MatchString(words[i]) {
			return Call{}, false
		}
		quoted[i] = words[i]
	}
	call.Args = map[string]any{ProgramTool: strings.Join(quoted, " ")}
	return call, true
}

// QuoteProgramPaths renders words as one program, applying folder-variable path
// formatting (via QuotePath) only to the known path operand positions in
// pathIndices while quoting all other words literally.
func QuoteProgramPaths(words []string, pathIndices []int, folders map[string]string) hostsyntax.Shell {
	isPath := make(map[int]bool, len(pathIndices))
	for _, idx := range pathIndices {
		isPath[idx] = true
	}
	quoted := make([]hostsyntax.Shell, len(words))
	for i, word := range words {
		if isPath[i] {
			quoted[i] = QuotePath(word, folders)
		} else if i == 0 {
			quoted[i] = hostsyntax.ShellCommand(word)
		} else {
			quoted[i] = hostsyntax.ShellWord(word)
		}
	}
	return hostsyntax.ShellJoin(quoted...)
}

// QuotePath formats a known path operand for shell reuse: paths under folders
// (mapping variable name -> directory) or session areas become "$name/rel" with
// double-quote escaping, preserving symlinks, uncollapsed ".." segments,
// terminal "/.", and trailing slashes verbatim; paths outside every folder (or
// whose ".." segments walk above a folder root) become a single-quoted absolute
// path.
func QuotePath(word string, folders map[string]string) hostsyntax.Shell {
	if filepath.IsAbs(word) {
		if name, suffix, hasSlash, ok := matchFolderVar(word, folders); ok {
			if !hasSlash {
				return hostsyntax.ShellVariablePath(name, "", false)
			}
			return hostsyntax.ShellVariablePath(name, suffix, suffix == "")
		}
		return hostsyntax.ShellQuotedWord(word)
	}
	trailingSlash := len(word) > 1 && strings.HasSuffix(filepath.ToSlash(word), "/")
	if area, rel, ok := projectroot.SessionAddress(word); ok {
		return hostsyntax.ShellVariablePath(area, strings.TrimRight(rel, "/"), trailingSlash)
	}
	if name, rel, ok := projectroot.ParseVariablePrefix(word); ok {
		if name == projectroot.VirtualScratchLabel || name == projectroot.VirtualOutputLabel {
			return hostsyntax.ShellVariablePath(name, strings.TrimRight(rel, "/"), trailingSlash)
		}
		if _, known := folders[name]; known {
			return hostsyntax.ShellVariablePath(name, strings.TrimRight(rel, "/"), trailingSlash)
		}
	}
	return hostsyntax.ShellWord(word)
}

// suffixStaysWithinRoot reports whether a raw slash-separated suffix never
// traverses above depth 0 (the matched root).
func suffixStaysWithinRoot(suffix string) bool {
	depth := 0
	for _, seg := range strings.Split(suffix, "/") {
		switch seg {
		case "", ".":
		case "..":
			depth--
			if depth < 0 {
				return false
			}
		default:
			depth++
		}
	}
	return true
}

func lexicalRelVerbatim(root, target string) (suffix string, hasSlash, ok bool) {
	if root == "" || target == "" {
		return "", false, false
	}
	rootSlash := filepath.ToSlash(root)
	targetSlash := filepath.ToSlash(target)
	if targetSlash == rootSlash {
		return "", false, true
	}
	prefix := rootSlash
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	if !strings.HasPrefix(targetSlash, prefix) {
		return "", false, false
	}
	rest := targetSlash[len(prefix):]
	if !suffixStaysWithinRoot(rest) {
		return "", false, false
	}
	return rest, true, true
}

// matchFolderVar matches an absolute path lexically against folder roots
// without calling filepath.Clean or EvalSymlinks on the target, preserving
// symlink entries, uncollapsed ".." segments (such as link/../x), terminal
// "/.", trailing slashes, missing final entries, sibling roots with
// overlapping prefixes, and deepest nested-root precedence.
func matchFolderVar(abs string, folders map[string]string) (name, suffix string, hasSlash, ok bool) {
	if len(folders) == 0 || !filepath.IsAbs(abs) {
		return "", "", false, false
	}
	var bestName, bestSuffix string
	var bestHasSlash bool
	bestLen := -1
	consider := func(varName, candidateRoot string) {
		r, slash, matched := lexicalRelVerbatim(candidateRoot, abs)
		if !matched {
			return
		}
		if len(candidateRoot) > bestLen || (len(candidateRoot) == bestLen && varName < bestName) {
			bestLen = len(candidateRoot)
			bestName = varName
			bestSuffix = r
			bestHasSlash = slash
		}
	}
	for varName, dir := range folders {
		dir = strings.TrimSpace(dir)
		if varName == "" || dir == "" {
			continue
		}
		cleanDir := filepath.Clean(dir)
		consider(varName, cleanDir)
		// If the folder root itself sits behind a host symlink alias (e.g. /var -> /private/var),
		// also match the canonical root prefix without ever dereferencing symlinks inside target.
		if canonDir := fspath.CanonicalPath(dir); canonDir != "" && canonDir != cleanDir {
			consider(varName, canonDir)
		}
	}
	if bestLen < 0 {
		return "", "", false, false
	}
	return bestName, bestSuffix, bestHasSlash, true
}

// Text renders the call the way copy shows it.
func (c Call) Text() hostsyntax.ToolCall {
	return hostsyntax.NewToolCall(c.Tool, c.Args, c.Partial && c.Program == "")
}

// Load builds the call that loads a deferred tool.
func Load(tool string) Call {
	return Call{Tool: LoaderTool, Args: map[string]any{"need": tool}}
}

// Sequence returns the calls that reach call on this request, or false when unreachable.
func (r Request) Sequence(ctx context.Context, call Call) ([]Call, bool) {
	if call.Program != "" {
		var admitted bool
		if len(call.words) > 0 {
			admitted = r.ProgramInvocation(ctx, probeWords(call)...)
		} else {
			admitted = r.Program(call.Program)
		}
		if !admitted {
			return nil, false
		}
	}
	_, hasSchema := r.ToolSchema(call.Tool)
	switch r.Status(call.Tool) {
	case Callable:
		if hasSchema && call.Program == "" && !callArgsAdmitted(r, "", call.Tool, hostsyntax.CanonicalArgs(call.Args)) {
			return nil, false
		}
		return []Call{call}, true
	case Loadable:
		load := Load(call.Tool)
		if call.Program != "" {
			return []Call{load, call}, true
		}
		if hasSchema {
			if !callArgsAdmitted(r, "", call.Tool, hostsyntax.CanonicalArgs(call.Args)) {
				return nil, false
			}
			return []Call{load, call}, true
		}
		if len(call.Args) > 0 {
			return []Call{load}, true
		}
		return []Call{load, call}, true
	default:
		return nil, false
	}
}

func callArgsAdmitted(r Request, prefix, tool string, args map[string]any) bool {
	for key, val := range args {
		path := key
		if prefix != "" {
			path = prefix + "." + key
		}
		if nested, ok := val.(map[string]any); ok {
			if !r.AcceptsField(tool, path) {
				return false
			}
			if !callArgsAdmitted(r, path, tool, nested) {
				return false
			}
			continue
		}
		if list, ok := val.([]any); ok {
			if !r.AcceptsField(tool, path) {
				return false
			}
			for _, elem := range list {
				if em, isMap := elem.(map[string]any); isMap {
					if !callArgsAdmitted(r, path, tool, em) {
						return false
					}
				} else if es, isStr := elem.(string); isStr && !r.AcceptsStringValue(tool, path, es) {
					return false
				}
			}
			continue
		}
		if s, ok := val.(string); ok {
			if !r.AcceptsStringValue(tool, path, s) {
				return false
			}
		} else if !r.AcceptsField(tool, path) {
			return false
		}
	}
	return true
}

// WithSessionAreas records whether the frozen turn's session @output and
// @scratch directories are actually mounted and readable on this request.
// A callable tool name alone never overrides an unavailable or restricted root.
func (r Request) WithSessionAreas(hasOutput, hasScratch bool) Request {
	r.outputAreaSet = true
	r.hasOutputArea = hasOutput
	r.scratchAreaSet = true
	r.hasScratchArea = hasScratch
	return r
}

// WithScratchArea records whether the frozen turn's session @scratch directory
// is actually mounted and readable on this request.
func (r Request) WithScratchArea(hasScratch bool) Request {
	r.scratchAreaSet = true
	r.hasScratchArea = hasScratch
	return r
}

// CanReadOutputFile reports whether an offered reader can open session files.
func (reach Request) CanReadOutputFile() bool {
	if !reach.Known() {
		return false
	}
	if reach.outputAreaSet && !reach.hasOutputArea {
		return false
	}
	if reach.Status("read") == Callable || reach.Status("python") == Callable {
		return true
	}
	return reach.CommandReadsFiles()
}

// CanReadScratchFile reports whether an offered reader can read session scratch
// files (via Portable Python's scratch mount or a callable command with an
// admitted catalog file-reading operation). Scratch readability stays distinct
// from output-file reach and scratch write authority.
func (reach Request) CanReadScratchFile() bool {
	if !reach.Known() {
		return false
	}
	if reach.scratchAreaSet && !reach.hasScratchArea {
		return false
	}
	if reach.Status("python") == Callable {
		return true
	}
	return reach.CommandReadsFiles()
}
