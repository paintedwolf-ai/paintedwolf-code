package commandprogram

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

type lazySecretBindings struct {
	load   func() (map[string]string, error)
	once   sync.Once
	values map[string]string
	err    error
}

func (l *lazySecretBindings) lookup(name string) (string, bool) {
	if l == nil || l.load == nil {
		return "", false
	}
	l.once.Do(func() {
		l.values, l.err = l.load()
	})
	if l.err != nil || len(l.values) == 0 {
		return "", false
	}
	val, ok := l.values[name]
	return val, ok
}

// variableBytes covers the map key, retained variable (including ordered value,
// key and folder projection headers, the borrowed folder name and the origins),
// and map overhead.
const variableBytes = 200

// Variables is one invocation frame's variables, export marks, positional
// parameters and last statuses. It implements ExpansionScope; the evaluator
// owns every mutation. Values are opaque text, so a secret reference stays a
// reference until a declared sink resolves it. Nothing persists past the
// invocation. Refusals carry no source span; the evaluator locates them at the
// assignment.
type Variables struct {
	memory            *toolcontract.ProgramMemory
	bounds            catalogBounds
	values            map[string]variable
	program           string
	positional        []string
	positionalRelease func()
	status            int
	pipeStatus        []int
	singlePipeStatus  int
	hasSinglePipe     bool
	background        string
	hasJob            bool
	// ifsUnset records an explicit unset IFS; until then IFS reads as its
	// default without holding program state.
	ifsUnset bool
	// secretLoader lazily loads the per-program managed-secret binding snapshot
	// on first lookup of an unassigned variable name, avoiding store reads and
	// allocations on secret-free programs.
	secretLoader *lazySecretBindings
	unsetSecrets map[string]bool
	// taken is where the content came from that the statement being run has
	// expanded or read.
	taken ContentOrigins
	// changes counts assignments, export marks and removals.
	changes int
}

const defaultIFS = " \t\n"

type variable struct {
	missingFolder  string
	value          string
	elements       map[int64]scalarAssignment
	ordered        []string
	orderedKeys    []int64
	orderedFolders []string
	array          bool
	set            bool
	exported       bool
	// own marks a variable the program set or exported itself, and source is the
	// text it did so with.
	own    bool
	source string
	// origins is where the value came from, one for a whole array.
	origins ContentOrigins
	release func()
}

var _ ExpansionScope = (*Variables)(nil)

// NewVariables starts a frame from the captured child environment, whose
// entries are exported. Every entry is charged to program_state_bytes.
func NewVariables(ctx context.Context, memory *toolcontract.ProgramMemory, program string, environment, positional []string) (*Variables, error) {
	if memory == nil {
		return nil, errors.New("invocation variables require aggregate state admission")
	}
	bounds, err := languageBounds()
	if err != nil {
		return nil, err
	}
	v := &Variables{memory: memory, bounds: bounds, values: map[string]variable{}, program: program}
	if err := v.SetPositional(ctx, positional); err != nil {
		return nil, err
	}
	for _, entry := range environment {
		name, value, ok := strings.Cut(entry, "=")
		// IFS is never taken from the environment.
		if !ok || name == "" || name == "IFS" {
			continue
		}
		if err := v.store(ctx, name, variable{value: value, set: true, exported: true}); err != nil {
			v.Close()
			return nil, err
		}
	}
	return v, nil
}

// SeedSecrets binds managed-secret variable names to their reference tokens
// without exporting them. Unexported variables are invisible to env, printenv,
// export -p, and child processes unless explicitly exported or prefixed.
func (v *Variables) SeedSecrets(ctx context.Context, bindings map[string]string) error {
	if len(bindings) == 0 {
		return nil
	}
	names := make([]string, 0, len(bindings))
	for name := range bindings {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !VariableName(name) || name == "IFS" || name == "PIPESTATUS" {
			continue
		}
		if existing, exists := v.values[name]; exists && existing.set {
			continue
		}
		if err := v.store(ctx, name, variable{value: bindings[name], set: true, exported: false}); err != nil {
			return err
		}
	}
	return nil
}

// VariableName reports a name assignments and $name expansion accept.
func VariableName(name string) bool {
	if name == "" || !(name[0] == '_' || isLetter(name[0])) {
		return false
	}
	for i := 1; i < len(name); i++ {
		if !(name[i] == '_' || isLetter(name[i]) || (name[i] >= '0' && name[i] <= '9')) {
			return false
		}
	}
	return true
}

func isLetter(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }

// Assign sets a variable in this frame, keeping its export mark.
func (v *Variables) Assign(ctx context.Context, name, value string) error {
	return v.assignScalar(ctx, name, scalarAssignment{value: value}, false)
}

// SecretLoadError returns any store error encountered by the lazy secret
// binding loader, or nil if no load failed.
func (v *Variables) SecretLoadError() error {
	if v == nil || v.secretLoader == nil {
		return nil
	}
	return v.secretLoader.err
}

// SetSecretBindingLoader attaches a lazy single-snapshot loader for managed
// secret bindings. Secret-free programs never invoke it.
func (v *Variables) SetSecretBindingLoader(load func() (map[string]string, error)) {
	if load == nil {
		return
	}
	v.secretLoader = &lazySecretBindings{load: load}
}

func (v *Variables) secretLookup(name string) (string, bool) {
	if v.secretLoader == nil || !VariableName(name) || name == "IFS" || name == "PIPESTATUS" {
		return "", false
	}
	if v.unsetSecrets != nil && v.unsetSecrets[name] {
		return "", false
	}
	return v.secretLoader.lookup(name)
}

// Export marks a variable for child environments; an unset name stays unset.
func (v *Variables) Export(ctx context.Context, name string) error {
	if err := assignable(v.bounds, name, ""); err != nil {
		return err
	}
	current, exists := v.values[name]
	if !exists {
		if val, ok := v.secretLookup(name); ok {
			current = variable{value: val, set: true}
		} else if err := v.SecretLoadError(); err != nil {
			return &ExpansionError{Code: policycode.SecretStoreUnavailable, Expected: err.Error()}
		}
	}
	current.own = current.own || !current.exported
	current.exported = true
	return v.store(ctx, name, current)
}

// Unset removes a variable and its export mark; expanding it is then empty.
func (v *Variables) Unset(name string) {
	v.changes++
	if name == "IFS" {
		v.ifsUnset = true
	}
	if v.secretLoader != nil {
		if v.unsetSecrets == nil {
			v.unsetSecrets = map[string]bool{}
		}
		v.unsetSecrets[name] = true
	}
	if current, ok := v.values[name]; ok {
		current.release()
		delete(v.values, name)
	}
}

// Environment returns the exported, set variables sorted by name, with overrides
// (a NAME=value prefix of one dispatch) applied without changing the frame.
func (v *Variables) Environment(ctx context.Context, overrides map[string]scalarAssignment) ([]string, []string, func(), error) {
	var count, size int64
	for name, entry := range v.values {
		if _, overridden := overrides[name]; entry.exported && entry.set && !entry.array && !overridden {
			count++
			size += int64(len(name) + len(entry.value) + 1)
		}
	}
	for name, value := range overrides {
		if err := assignable(v.bounds, name, value.value); err != nil {
			return nil, nil, nil, err
		}
		count++
		size += int64(len(name) + len(value.value) + 1)
	}
	if size > v.bounds.maximum["environment_bytes"] {
		return nil, nil, nil, v.bounds.exceeded("environment_bytes", size, toolcontract.SourceSpan{})
	}
	// Names, output string headers and NAME=value text coexist with the frame.
	release, err := v.memory.Reserve(ctx, count*32+size)
	if err != nil {
		return nil, nil, nil, err
	}
	names := make([]string, 0, count)
	for name, entry := range v.values {
		if _, overridden := overrides[name]; entry.exported && entry.set && !entry.array && !overridden {
			names = append(names, name)
		}
	}
	for name := range overrides {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]string, 0, len(names))
	// Reuse the metered names backing array for the sorted subset
	// whose effective values contain missing folder expansions.
	missing := names[:0]
	for _, name := range names {
		value, overridden := overrides[name]
		if !overridden {
			entry := v.values[name]
			value = scalarAssignment{value: entry.value, missingFolder: entry.missingFolder}
		}
		if value.missingFolder != "" {
			missing = append(missing, name)
		}
		out = append(out, name+"="+value.value)
	}
	return out, missing, release, nil
}

// Clone copies the frame for an isolated group or substitution unit.
func (v *Variables) Clone(ctx context.Context) (*Variables, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	clone := &Variables{memory: v.memory, bounds: v.bounds, values: map[string]variable{}, program: v.program, status: v.status, pipeStatus: v.pipeStatus, singlePipeStatus: v.singlePipeStatus, hasSinglePipe: v.hasSinglePipe, background: v.background, hasJob: v.hasJob, ifsUnset: v.ifsUnset, secretLoader: v.secretLoader}
	if len(v.unsetSecrets) > 0 {
		clone.unsetSecrets = make(map[string]bool, len(v.unsetSecrets))
		for name, removed := range v.unsetSecrets {
			clone.unsetSecrets[name] = removed
		}
	}
	if err := clone.SetPositional(ctx, v.positional); err != nil {
		return nil, err
	}
	for name, entry := range v.values {
		if err := clone.replace(ctx, name, variableSize(name, entry), func() variable {
			copied := entry
			if entry.array {
				copied = indexedVariable(copyElements(entry), entry.exported, entry.origins)
			}
			return copied
		}); err != nil {
			clone.Close()
			return nil, err
		}
	}
	return clone, nil
}

// same reports that a command sees the same variables in both frames. moved
// leaves out the two that a change of folder sets.
func (v *Variables) same(other *Variables, moved bool) bool {
	covers := func(a, b *Variables) bool {
		for name, entry := range a.values {
			if moved && (name == "PWD" || name == "OLDPWD") {
				continue
			}
			against, ok := b.values[name]
			if !ok || entry.set != against.set || entry.exported != against.exported || entry.array != against.array ||
				entry.value != against.value || entry.missingFolder != against.missingFolder || !maps.Equal(entry.elements, against.elements) {
				return false
			}
		}
		return true
	}
	return v.ifsUnset == other.ifsUnset && maps.Equal(v.unsetSecrets, other.unsetSecrets) &&
		slices.Equal(v.positional, other.positional) && covers(v, other) && covers(other, v)
}

// Close releases the frame's retained state.
func (v *Variables) Close() {
	if v.positionalRelease != nil {
		v.positionalRelease()
		v.positionalRelease = nil
	}
	for name := range v.values {
		v.Unset(name)
	}
}

func (v *Variables) SetPositional(ctx context.Context, positional []string) error {
	var size int64
	for _, value := range positional {
		size += int64(len(value) + 16)
	}
	release, err := v.memory.ReserveProgramState(ctx, size)
	if err != nil {
		return err
	}
	values := append([]string(nil), positional...)
	if v.positionalRelease != nil {
		v.positionalRelease()
	}
	v.positional, v.positionalRelease = values, release
	return nil
}
func (v *Variables) SetStatus(status int) { v.status = status }
func (v *Variables) SetPipeStatus(statuses []int) {
	// Callers hand over an immutable status vector.
	v.pipeStatus = statuses
	v.hasSinglePipe = false
}

func (v *Variables) SetSinglePipeStatus(status int) {
	v.pipeStatus = nil
	v.singlePipeStatus = status
	v.hasSinglePipe = true
}
func (v *Variables) SetBackground(job string) {
	v.background, v.hasJob = job, true
}

func (v *Variables) Variable(name string) (string, bool) {
	entry, ok := v.values[name]
	if !ok {
		if name == "IFS" && !v.ifsUnset {
			return defaultIFS, true
		}
		return v.secretLookup(name)
	}
	if entry.array {
		val, ok := entry.elements[0]
		return val.value, ok
	}
	return entry.value, entry.set
}

func (v *Variables) VariableElement(name string, index int64) (string, bool) {
	if index < 0 {
		return "", false
	}
	if name == "PIPESTATUS" {
		statuses := v.PipeStatus()
		if index >= int64(len(statuses)) {
			return "", false
		}
		return itoaStatus(statuses[index]), true
	}
	entry := v.values[name]
	if entry.array {
		val, ok := entry.elements[index]
		return val.value, ok
	}
	if entry.set && index == 0 {
		return entry.value, true
	}
	return "", false
}

// VariableElements borrows a read-only projection retained with the variable.
func (v *Variables) VariableElements(name string) ([]string, bool) {
	if name == "PIPESTATUS" {
		statuses := v.PipeStatus()
		out := make([]string, len(statuses))
		for i, s := range statuses {
			out[i] = itoaStatus(s)
		}
		return out, true
	}
	entry := v.values[name]
	if !entry.set {
		return nil, false
	}
	if !entry.array {
		return []string{entry.value}, true
	}
	return entry.ordered, true
}

// VariableElementKeys borrows the sorted index projection of an indexed array.
// Dense variables (scalars and PIPESTATUS) return nil.
func (v *Variables) VariableElementKeys(name string) []int64 {
	if name == "PIPESTATUS" {
		return nil
	}
	entry := v.values[name]
	if !entry.set || !entry.array {
		return nil
	}
	return entry.orderedKeys
}

func itoaStatus(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
func (v *Variables) ProgramName() string { return v.program }
func (v *Variables) Positional() []string {
	return v.positional
}
func (v *Variables) LastStatus() int { return v.status }
func (v *Variables) PipeStatus() []int {
	if len(v.pipeStatus) > 0 {
		return v.pipeStatus
	}
	if v.hasSinglePipe {
		return []int{v.singlePipeStatus}
	}
	return []int{v.status}
}
func (v *Variables) LastBackground() (string, bool) {
	return v.background, v.hasJob
}

func assignable(bounds catalogBounds, name, value string) error {
	switch {
	case !VariableName(name):
		return invalidValue(toolcontract.SourceSpan{}, "a variable name")
	case name == "PIPESTATUS":
		return &ExpansionError{Code: policycode.CommandSyntaxUnsupported, Expected: "read-only PIPESTATUS"}
	case strings.IndexByte(value, 0) >= 0:
		return invalidValue(toolcontract.SourceSpan{}, "variable values without NUL bytes")
	case int64(len(value)) > bounds.maximum["variable_value_bytes"]:
		return bounds.exceeded("variable_value_bytes", int64(len(value)), toolcontract.SourceSpan{})
	}
	return nil
}

// store charges already-owned text and metadata before retaining another entry.
func (v *Variables) store(ctx context.Context, name string, entry variable) error {
	return v.replace(ctx, name, variableSize(name, entry), func() variable { return entry })
}

func variableSize(name string, entry variable) int64 {
	bytes := int64(len(name) + len(entry.value) + len(entry.source) + variableBytes)
	for _, elem := range entry.elements {
		bytes += int64(len(elem.value) + arrayElementBytes)
	}
	return bytes
}

// replace admits the replacement before constructing it. Both generations stay
// charged until the new value is installed; refusal leaves the old value intact.
func (v *Variables) replace(ctx context.Context, name string, bytes int64, build func() variable) error {
	previous, replacing := v.values[name]
	if count := int64(len(v.values) + 1); !replacing && count > v.bounds.maximum["variable_count"] {
		return v.bounds.exceeded("variable_count", count, toolcontract.SourceSpan{})
	}
	release, err := v.memory.ReserveProgramState(ctx, bytes)
	if err != nil {
		return err
	}
	entry := build()
	entry.release = release
	v.values[name] = entry
	v.changes++
	if replacing {
		previous.release()
	}
	return nil
}
