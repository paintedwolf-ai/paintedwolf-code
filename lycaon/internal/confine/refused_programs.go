package confine

import (
	"cmp"
	"path/filepath"
	"slices"
)

// maxRefusedPrograms bounds the programs one command names.
const maxRefusedPrograms = 32

// RefusedProgram is what the sandbox refused one program of a command, kept
// with how that program ended.
type RefusedProgram struct {
	// Program is the base name of its executable.
	Program string
	// Commands are the command lines that brought an operation of Refusals that
	// this program had not been refused before.
	Commands []string
	Refusals SandboxRefusals
}

// RefusedPrograms are a command's refused programs, one entry for each.
type RefusedPrograms []RefusedProgram

// refusedProgram is one program's entry, or none if nothing was refused.
func refusedProgram(program, command string, refusals SandboxRefusals) RefusedPrograms {
	if len(refusals.Refusals) == 0 {
		return nil
	}
	return RefusedPrograms{{Program: filepath.Base(cmp.Or(program, command)), Commands: []string{command}, Refusals: refusals}}
}

// Merge joins more ends of a command's refused programs. A program that ends
// the same way again, as in a loop, adds no command line.
func (p RefusedPrograms) Merge(other RefusedPrograms) RefusedPrograms {
	out := slices.Clone(p)
	for _, program := range other {
		i := slices.IndexFunc(out, func(known RefusedProgram) bool { return known.Program == program.Program })
		if i < 0 {
			if len(out) < maxRefusedPrograms {
				out = append(out, program)
			}
			continue
		}
		known := &out[i]
		if slices.ContainsFunc(program.Refusals.operations(), func(operation string) bool {
			return !slices.Contains(known.Refusals.operations(), operation)
		}) {
			known.Commands = slices.Concat(known.Commands, slices.DeleteFunc(slices.Clone(program.Commands), func(command string) bool {
				return slices.Contains(known.Commands, command)
			}))
		}
		known.Refusals = known.Refusals.Merge(program.Refusals)
	}
	return out
}

// Refusals is what the sandbox refused these programs together.
func (p RefusedPrograms) Refusals() SandboxRefusals {
	var out SandboxRefusals
	for _, program := range p {
		out = out.Merge(program.Refusals)
	}
	return out
}

// RefusedRecovery reports whether the named program, or a process it started,
// was refused something that recovery would open.
func (p RefusedPrograms) RefusedRecovery(name string, recovery RefusalRecovery) bool {
	return slices.ContainsFunc(p, func(program RefusedProgram) bool {
		return program.Program == name && slices.ContainsFunc(program.Refusals.Refusals, func(refusal SandboxRefusal) bool {
			return refusal.Recovery == recovery
		})
	})
}

// Commands are the command lines of these programs.
func (p RefusedPrograms) Commands() []string {
	var out []string
	for _, program := range p {
		out = append(out, program.Commands...)
	}
	return out
}

// Count is the number of distinct programs and operations.
func (p RefusedPrograms) Count() int {
	n := 0
	for _, program := range p {
		n += len(program.Refusals.operations())
	}
	return n
}

// operations are the distinct operations refused.
func (s SandboxRefusals) operations() []string {
	var out []string
	for _, refusal := range s.Refusals {
		if !slices.Contains(out, refusal.Operation) {
			out = append(out, refusal.Operation)
		}
	}
	return out
}
