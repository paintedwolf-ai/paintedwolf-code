package toolreach

import (
	"context"
	"maps"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/commandmode"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// ProgramTable holds frozen program and effect-mode admission for one request.
type ProgramTable struct {
	programs            Programs
	modes               ProgramModes
	recordRelations     RecordRelations
	databaseCommands    DatabaseCommands
	redirectPublication bool
	recordsDatabase     string
	recordWrites        map[string]bool
	rootDatabases       map[string]string
}

// NewProgramTable builds a frozen program and effect-mode table from admitted maps.
func NewProgramTable(programs map[string]bool, modes map[string]map[string]bool) *ProgramTable {
	progCopy := maps.Clone(programs)
	modeCopy := make(map[string]map[string]bool, len(modes))
	for k, v := range modes {
		modeCopy[k] = maps.Clone(v)
	}
	return &ProgramTable{
		programs: func(name string) bool { return progCopy[name] },
		modes:    func(name, mode string) bool { return modeCopy[name][mode] },
	}
}

// WithRedirectPublication returns a copy of t with output-redirect publication
// authority set (matching write-owner RedirectPublication admission).
func (t *ProgramTable) WithRedirectPublication(allowed bool) *ProgramTable {
	if t == nil {
		return nil
	}
	cp := *t
	cp.redirectPublication = allowed
	return &cp
}

// RedirectPublication reports whether output redirection (>, >>) through the
// write owner is admitted in the table.
func (t *ProgramTable) RedirectPublication() bool {
	return t != nil && t.redirectPublication
}

// WithRecordsDatabase returns a copy of t whose turn addresses the session
// records by this quoted command word.
func (t *ProgramTable) WithRecordsDatabase(operand string) *ProgramTable {
	if t == nil {
		return nil
	}
	cp := *t
	cp.recordsDatabase = operand
	return &cp
}

// WithRecordWrites returns a copy of t with the record operations that the
// turn's profile grants.
func (t *ProgramTable) WithRecordWrites(operations map[string]bool) *ProgramTable {
	if t == nil {
		return nil
	}
	cp := *t
	cp.recordWrites = maps.Clone(operations)
	return &cp
}

// WithRootDatabases returns a copy of t whose turn addresses the database of each
// folder, by root id, with these quoted command words.
func (t *ProgramTable) WithRootDatabases(operands map[string]string) *ProgramTable {
	if t == nil {
		return nil
	}
	cp := *t
	cp.rootDatabases = operands
	return &cp
}

// WithRecordRelations returns a copy of t with per-relation record read
// authority attached (used by narrowed readers and relation-reach policies).
func (t *ProgramTable) WithRecordRelations(relations RecordRelations) *ProgramTable {
	if t == nil {
		return nil
	}
	cp := *t
	cp.recordRelations = relations
	return &cp
}

// RecordRelations returns the per-relation record read predicate attached to t, if any.
func (t *ProgramTable) RecordRelations() RecordRelations {
	if t == nil {
		return nil
	}
	return t.recordRelations
}

// WithDatabaseCommands returns a copy of t that answers whole database commands.
func (t *ProgramTable) WithDatabaseCommands(commands DatabaseCommands) *ProgramTable {
	if t == nil {
		return nil
	}
	cp := *t
	cp.databaseCommands = commands
	return &cp
}

// TableFromPrograms wraps a program predicate without assuming mutating modes.
func TableFromPrograms(programs Programs) *ProgramTable {
	if programs == nil {
		return nil
	}
	return &ProgramTable{programs: programs}
}

// Program reports whether command name is admitted in the table.
func (t *ProgramTable) Program(name string) bool {
	return t != nil && t.programs != nil && t.programs(name)
}

// Mode reports whether command name and effect mode are admitted in the table.
func (t *ProgramTable) Mode(name, mode string) bool {
	if t == nil || !commandmode.KnownMode(name, mode) {
		return false
	}
	if t.modes != nil {
		return t.modes(name, mode)
	}
	return t.programs != nil && t.programs(name) && loadGuaranteedModes()[name][mode]
}

var loadGuaranteedModes = sync.OnceValue(func() map[string]map[string]bool {
	guaranteed := map[string]map[string]bool{}
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	if err != nil {
		return guaranteed
	}
	readOnly, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	allEffects := toolcontract.AllCommandEffects() | toolcontract.AllCommandTokens()
	for _, spec := range catalog.Commands {
		modes := make(map[string]bool, len(spec.Effects))
		if len(spec.Effects) == 1 {
			modes[spec.Effects[0].Mode] = true
		} else {
			for _, target := range spec.Effects {
				reqEffects, err := target.CommandEffects(&allEffects)
				if err != nil {
					continue
				}
				subsetOfAll := true
				for _, other := range spec.Effects {
					otherEffects, err := other.CommandEffects(&readOnly)
					if err != nil || !(otherEffects | readOnly).Allows(reqEffects) {
						subsetOfAll = false
						break
					}
				}
				modes[target.Mode] = subsetOfAll
			}
		}
		guaranteed[spec.Name] = modes
	}
	return guaranteed
})

// RedirectPublication reports whether output redirection (>, >>) through the
// write owner is admitted on this request (preserving loadable command routes).
func (r Request) RedirectPublication() bool {
	return r.Status(ProgramTool) != Absent && r.redirectPublication
}

// ProgramMode reports whether command name and effect mode are admitted on this request.
func (r Request) ProgramMode(name, mode string) bool {
	if r.Status(ProgramTool) == Absent || !commandmode.KnownMode(name, mode) {
		return false
	}
	if r.programModes != nil {
		return r.programModes(name, mode)
	}
	if r.programs == nil || !r.programs(name) {
		return false
	}
	return loadGuaranteedModes()[name][mode]
}

// ProgramChangesFiles reports whether the request admits name for changing
// files: in a mode that writes them, or by redirecting what it prints.
func (r Request) ProgramChangesFiles(name string) bool {
	return r.RedirectPublication() && r.Program(name) ||
		slices.ContainsFunc(writingModes()[name], func(mode string) bool { return r.ProgramMode(name, mode) })
}

// writingModes lists each program's effect modes that change files themselves.
var writingModes = sync.OnceValue(func() map[string][]string {
	writing := map[string][]string{}
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	if err != nil {
		return writing
	}
	child, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	mutation, _ := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	for _, spec := range catalog.Commands {
		for _, requirement := range spec.Effects {
			if effects, err := requirement.CommandEffects(&child); err == nil && effects.Allows(mutation) {
				writing[spec.Name] = append(writing[spec.Name], requirement.Mode)
			}
		}
	}
	return writing
})

// ProgramInvocation reports whether concrete command words are admitted on this request.
func (r Request) ProgramInvocation(ctx context.Context, words ...string) bool {
	if r.Status(ProgramTool) == Absent || len(words) == 0 {
		return false
	}
	bound, ok := commandmode.Resolve(ctx, words)
	if !ok {
		return false
	}
	if !r.ProgramMode(bound.Command, bound.Mode) &&
		(bound.ReadOnlyMode == "" || !r.ProgramMode(bound.Command, bound.ReadOnlyMode)) {
		return false
	}
	// The program may run while the records its statement reads are withheld.
	return bound.Command != "sqlite3" || r.databaseCommands != nil && r.databaseCommands(ctx, words)
}

func probeWords(call Call) []string {
	if len(call.probe) > 0 {
		return call.probe
	}
	return call.words
}
