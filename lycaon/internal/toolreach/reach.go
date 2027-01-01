// Package toolreach reports what a reader can call on a frozen model request.
package toolreach

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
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
	offered             []string
	plan                toolsurface.Plan
	programs            Programs
	programModes        ProgramModes
	recordRelations     RecordRelations
	databaseCommands    DatabaseCommands
	redirectPublication bool
	recordsDatabase     string
	recordWrites        map[string]bool
	rootDatabases       map[string]string
	schemas             map[string]map[string]any
	known               bool
}

// Programs reports whether a request's profile and surface admit a native command.
type Programs func(name string) bool

// ProgramModes reports whether a request's profile and surface admit a catalog command mode.
type ProgramModes func(name, mode string) bool

// RecordRelations reports whether the invocation's bound records authority
// admits reading relation against rootID (empty for session-scoped records).
type RecordRelations func(relation, rootID string) bool

// DatabaseCommands reports whether sqlite3 words prepare against the reader's
// schema and read only relations the reader may read.
type DatabaseCommands func(ctx context.Context, words []string) bool

// Freeze captures the tool names offered on a request and its availability plan.
func Freeze(offered []string, plan toolsurface.Plan) Request {
	return Request{offered: slices.Clone(offered), plan: plan, known: true}
}

// Offered freezes a request that defers nothing.
func Offered(names []string) Request { return Freeze(names, toolsurface.Plan{}) }

// Offering returns r for a request that carries exactly these tools, keeping
// what r knows of its deferred tools and programs.
func (r Request) Offering(names []string, schemas map[string]map[string]any) Request {
	merged := make(map[string]map[string]any, len(r.schemas)+len(schemas))
	maps.Copy(merged, r.schemas)
	maps.Copy(merged, schemas)
	r.offered, r.schemas, r.known = slices.Clone(names), merged, true
	return r
}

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
		r.recordRelations = nil
		r.databaseCommands = nil
		r.redirectPublication = false
		r.recordsDatabase = ""
		r.recordWrites = nil
		r.rootDatabases = nil
		return r
	}
	r.programs = table.Program
	r.programModes = table.Mode
	r.recordRelations = table.RecordRelations()
	r.databaseCommands = table.databaseCommands
	r.redirectPublication = table.RedirectPublication()
	r.recordsDatabase = table.recordsDatabase
	r.recordWrites = table.recordWrites
	r.rootDatabases = table.rootDatabases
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

// EnumValues lists the values tool's projected schema offers for a top-level
// field, or nil when the tool is not offered or the field is free.
func (r Request) EnumValues(tool, field string) []string {
	if r.Status(tool) != Callable {
		return nil
	}
	schema, _ := r.ToolSchema(tool)
	properties, _ := schema["properties"].(map[string]any)
	property, _ := properties[field].(map[string]any)
	enum, _ := property["enum"].([]any)
	var values []string
	for _, value := range enum {
		if text, ok := value.(string); ok {
			values = append(values, text)
		}
	}
	return values
}

// Program reports whether a native program can enter the reader's next call.
func (r Request) Program(name string) bool {
	return r.Status(ProgramTool) != Absent && r.programs != nil && r.programs(name)
}

// RecordRelation reports whether the reader's bound records authority permits
// a direct read-only sqlite3 query for relation on rootID, and verifies that
// the same specific rootID (when non-empty) is still present in visibleRoots.
// Missing records authority fails closed.
func (r Request) RecordRelation(relation, rootID string, visibleRoots map[string]bool) bool {
	if !r.ProgramMode("sqlite3", "query") || r.recordRelations == nil {
		return false
	}
	relation = strings.TrimSpace(relation)
	if relation == "" {
		return false
	}
	rootID = strings.TrimSpace(rootID)
	if rootID != "" && !visibleRoots[rootID] {
		return false
	}
	return r.recordRelations(relation, rootID)
}

// Known reports whether this value describes an actual request.
func (r Request) Known() bool { return r.known }

// OfferedNames returns the frozen schema names.
func (r Request) OfferedNames() []string { return slices.Clone(r.offered) }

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
		Args:    map[string]any{ProgramTool: QuoteProgram(words)},
		words:   slices.Clone(words),
	}
}

// hostOperand is a host-quoted database word: one double-quoted word whose
// only expansion is the leading namespace variable, alone or with a name.
var hostOperand = regexp.MustCompile(`^"\$[A-Za-z_][A-Za-z0-9_]*(?:/(?:\\.|[^"\\$\x60])+)?"$`)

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
		quoted[i] = quoteWord(word)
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

// RecordsDatabase is the command word under which this request can query the
// relation now, or empty when it cannot.
func (r Request) RecordsDatabase(relation recordrelations.Name) string {
	if r.Status(ProgramTool) != Callable || !r.RecordRelation(string(relation), "", nil) {
		return ""
	}
	return r.recordsDatabase
}

// WritesRecord reports whether this request can run the record operation now.
func (r Request) WritesRecord(operation string) bool {
	return r.Status(ProgramTool) == Callable && r.recordsDatabase != "" && r.recordWrites[operation]
}

// RootDatabase is the command word under which this request can query the
// relation of one folder now, or empty when it cannot.
func (r Request) RootDatabase(relation recordrelations.Name, rootID string) string {
	operand := r.rootDatabases[rootID]
	if operand == "" || r.Status(ProgramTool) != Callable || !r.RecordRelation(string(relation), rootID, map[string]bool{rootID: true}) {
		return ""
	}
	return operand
}

// FileHistory is the query for the recorded changes of a file, or of a whole
// folder without a path, with the command word of its database. Both are empty
// when this request cannot run it.
func (r Request) FileHistory(rootID, path string) (database, query string) {
	relation, args := recordrelations.SourceFiles, map[string]any{}
	if path != "" {
		relation, args["path"] = recordrelations.SourceChanges, path
	}
	place := func(string) (string, string, bool) {
		operand := r.RootDatabase(relation, rootID)
		return operand, path, operand != ""
	}
	call, ok := recordrelations.StatementForCall(releasedHistoryTool, args, place)
	if !ok {
		return "", ""
	}
	return call.Database, call.SQL
}

// releasedHistoryTool is the released tool whose declared reads state which
// columns tell a file's history.
const releasedHistoryTool = "source_history"

// ReadsHistory reports whether the reader can get back what its session said and
// saw: from the session records or, without those, through recall.
func (r Request) ReadsHistory() bool {
	return r.RecordsDatabase(recordrelations.Messages) != "" || r.recallsHistory()
}

func (r Request) recallsHistory() bool {
	return r.Status(toolcontract.ToolRecall) == Callable &&
		r.AcceptsField(toolcontract.ToolRecall, "query") &&
		r.AcceptsField(toolcontract.ToolRecall, "history.after_ord") &&
		r.AcceptsField(toolcontract.ToolRecall, "history.through_ord") &&
		r.AcceptsField(toolcontract.ToolRecall, "history.message_id") &&
		r.AcceptsEnumValue(toolcontract.ToolRecall, "history.format", "record")
}

// RecordCall runs one statement on the session records, addressed as this turn
// addresses them. It reports false when the turn has no such database.
func (r Request) RecordCall(statement string) (Call, bool) {
	if statement == "" || r.recordsDatabase == "" {
		return Call{}, false
	}
	return ProgramCallWithOperands([]string{"sqlite3", "-readonly", r.recordsDatabase, statement}, []int{2})
}

// RecordWrite is the call that runs one write of the session records, from a
// quoted heredoc so that text in it stays as written. It reports false when the
// turn does not grant the operation.
func (r Request) RecordWrite(operation, statement string) (Call, bool) {
	if statement == "" || !r.WritesRecord(operation) {
		return Call{}, false
	}
	call, ok := ProgramCallWithOperands([]string{"sqlite3", r.recordsDatabase, statement}, []int{1})
	if ok {
		call.Args = map[string]any{ProgramTool: recordrelations.SQLiteCommand(r.recordsDatabase, statement)}
	}
	return call, ok
}

var plainWord = regexp.MustCompile(`^[A-Za-z0-9_./:=@%+,-]+$`)

var doubleQuoteReplacer = strings.NewReplacer(
	`\`, `\\`,
	`"`, `\"`,
	`$`, `\$`,
	"`", "\\`",
)

// QuoteProgram renders words as one native program, quoting every word
// literally so arguments (such as printf operands) round-trip unchanged.
func QuoteProgram(words []string) string {
	quoted := make([]string, len(words))
	for i, word := range words {
		quoted[i] = quoteWord(word)
	}
	return strings.Join(quoted, " ")
}

// QuoteProgramPaths renders words as one program, applying folder-variable path
// formatting (via QuotePath) only to the known path operand positions in
// pathIndices while quoting all other words literally.
func QuoteProgramPaths(words []string, pathIndices []int, folders map[string]string) string {
	var isPath map[int]bool
	if len(pathIndices) > 0 {
		isPath = make(map[int]bool, len(pathIndices))
		for _, idx := range pathIndices {
			isPath[idx] = true
		}
	}
	quoted := make([]string, len(words))
	for i, word := range words {
		if isPath[i] {
			quoted[i] = QuotePath(word, folders)
		} else {
			quoted[i] = quoteWord(word)
		}
	}
	return strings.Join(quoted, " ")
}

// QuotePath formats a known path operand for shell reuse: paths under folders
// (mapping variable name -> directory) or session areas become "$name/rel" with
// double-quote escaping, preserving symlinks, uncollapsed ".." segments,
// terminal "/.", and trailing slashes verbatim; paths outside every folder (or
// whose ".." segments walk above a folder root) become a single-quoted absolute
// path.
func QuotePath(word string, folders map[string]string) string {
	if filepath.IsAbs(word) {
		if name, suffix, hasSlash, ok := matchFolderVar(word, folders); ok {
			if !hasSlash {
				return `"$` + name + `"`
			}
			return `"$` + name + `/` + doubleQuoteReplacer.Replace(suffix) + `"`
		}
		return singleQuoteWord(word)
	}
	trailingSlash := len(word) > 1 && strings.HasSuffix(filepath.ToSlash(word), "/")
	if area, rel, ok := projectroot.SessionAddress(word); ok {
		return quoteVarPath(area, strings.TrimRight(rel, "/"), trailingSlash)
	}
	if name, rel, ok := projectroot.ParseVariablePrefix(word); ok {
		if name == projectroot.VirtualScratchLabel || name == projectroot.VirtualOutputLabel {
			return quoteVarPath(name, strings.TrimRight(rel, "/"), trailingSlash)
		}
		if _, known := folders[name]; known {
			return quoteVarPath(name, strings.TrimRight(rel, "/"), trailingSlash)
		}
	}
	return quoteWord(word)
}

func quoteVarPath(name, rel string, trailingSlash bool) string {
	suffix := ""
	if trailingSlash {
		suffix = "/"
	}
	if rel == "" {
		return `"$` + name + suffix + `"`
	}
	return `"$` + name + `/` + doubleQuoteReplacer.Replace(rel) + suffix + `"`
}

func singleQuoteWord(word string) string {
	return "'" + strings.ReplaceAll(word, "'", `'\''`) + "'"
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

// quoteWord renders a single literal word so it round-trips unchanged through
// shell evaluation.
func quoteWord(word string) string {
	if plainWord.MatchString(word) && !strings.HasPrefix(word, "@") {
		return word
	}
	// A quoted value inside the word stays readable between double quotes.
	if strings.Contains(word, "'") && !strings.ContainsAny(word, "\\\"$`") && !strings.HasPrefix(word, "@") {
		return `"` + word + `"`
	}
	return singleQuoteWord(word)
}

// Text renders the call the way copy shows it.
func (c Call) Text() string {
	parts := flattenArgs("", canonicalMap(c.Args))
	if c.Partial && c.Program == "" {
		parts = append(parts, "…")
	}
	return "`" + c.Tool + "(" + strings.Join(parts, ", ") + ")`"
}

var argKeyIdentRe = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

func flattenArgs(prefix string, args map[string]any) []string {
	keys := make([]string, 0, len(args))
	for key := range args {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var out []string
	for _, key := range keys {
		path := key
		if prefix != "" {
			path = prefix + "." + key
		}
		if nested, ok := args[key].(map[string]any); ok {
			if len(nested) == 0 {
				out = append(out, path+"={}")
				continue
			}
			if argKeyIdentRe.MatchString(key) && canFlattenDottedKeys(nested) {
				out = append(out, flattenArgs(path, nested)...)
				continue
			}
		}
		out = append(out, path+"="+argText(args[key]))
	}
	return out
}

func canFlattenDottedKeys(m map[string]any) bool {
	for k := range m {
		if !argKeyIdentRe.MatchString(k) {
			return false
		}
	}
	return true
}

func quoteCallString(s string) string {
	return strings.ReplaceAll(strconv.Quote(s), "`", `\u0060`)
}

func canonicalMap(in map[string]any) map[string]any {
	if len(in) == 0 {
		return in
	}
	if raw, err := json.Marshal(in); err == nil {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		var out map[string]any
		if dec.Decode(&out) == nil {
			return out
		}
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		if raw, err := json.Marshal(v); err == nil {
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.UseNumber()
			var decoded any
			if dec.Decode(&decoded) == nil {
				out[k] = decoded
				continue
			}
		}
		out[k] = fmt.Sprint(v)
	}
	return out
}

func argText(value any) string {
	switch v := value.(type) {
	case nil:
		return "null"
	case string:
		return quoteCallString(v)
	case bool:
		return strconv.FormatBool(v)
	case json.Number:
		return v.String()
	case []any:
		items := make([]string, len(v))
		for i, elem := range v {
			items[i] = argText(elem)
		}
		return "[" + strings.Join(items, ", ") + "]"
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		entries := make([]string, len(keys))
		for i, k := range keys {
			entries[i] = quoteCallString(k) + ": " + argText(v[k])
		}
		return "{" + strings.Join(entries, ", ") + "}"
	default:
		return quoteCallString(fmt.Sprint(v))
	}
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
		if hasSchema && call.Program == "" && !callArgsAdmitted(r, "", call.Tool, canonicalMap(call.Args)) {
			return nil, false
		}
		return []Call{call}, true
	case Loadable:
		load := Load(call.Tool)
		if call.Program != "" {
			return []Call{load, call}, true
		}
		if hasSchema {
			if !callArgsAdmitted(r, "", call.Tool, canonicalMap(call.Args)) {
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
