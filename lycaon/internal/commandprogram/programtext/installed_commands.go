package programtext

import (
	"cmp"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/packageexec"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// maxProgramStarters bounds the programs read that only start another one.
const maxProgramStarters = 8

// Installed is what the words of an installed program have it run.
type Installed struct {
	// Names are the catalog commands it may run as, and those of the programs it
	// starts, as env and a shell do; none for a program the catalog does not have.
	// A subcommand the words do not decide, such as a person's own alias, may be any
	// of the program's.
	Names []string
	// Started are the words of each program it starts.
	Started [][]string
	// Unread is the program among them that starts a command which the words do not
	// name, if there is one.
	Unread string
}

// InstalledCommands reads what argv has an installed program run.
func InstalledCommands(argv []string) Installed {
	return installedCommands(argv, maxProgramStarters)
}

func installedCommands(argv []string, starters int) Installed {
	out := Installed{Names: programCommands(argv)}
	if len(argv) == 0 {
		return out
	}
	started, unread := packageexec.StartedPrograms(exec.Stage{Name: argv[0], Args: argv[1:]})
	if unread || starters == 0 && len(started) > 0 {
		out.Unread = filepath.Base(argv[0])
	}
	if starters == 0 {
		return out
	}
	for _, program := range started {
		words := append([]string{program.Name}, program.Args...)
		inner := installedCommands(words, starters-1)
		out.Names = append(out.Names, inner.Names...)
		out.Started = append(append(out.Started, words), inner.Started...)
		out.Unread = cmp.Or(out.Unread, inner.Unread)
	}
	return out
}

// CommandNames are the names of the host's own commands.
func CommandNames() []string {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	if err != nil {
		return nil
	}
	names := make([]string, len(catalog.Commands))
	for i, command := range catalog.Commands {
		names[i] = command.Name
	}
	return names
}

func programCommands(argv []string) []string {
	if len(argv) == 0 {
		return nil
	}
	argv = slices.Clone(argv)
	argv[0] = filepath.Base(argv[0])
	if name, subcommand, ok := strings.Cut(argv[0], "-"); ok && len(commandprogram.CommandFamily(argv[0])) == 0 {
		// The program's own directory holds its subcommands as "git-commit".
		if program := installedProgram(commandprogram.CommandFamily(name)); program != nil && slices.Contains(program.Subcommands, subcommand) {
			argv = append([]string{name, subcommand}, argv[1:]...)
		}
	}
	family := commandprogram.CommandFamily(argv[0])
	if program := installedProgram(family); program != nil {
		rest, decided := programSubcommand(program, argv[1:])
		if !decided {
			names := make([]string, len(family))
			for i, command := range family {
				names[i] = command.Name
			}
			return names
		}
		argv = append(argv[:1:1], rest...)
	}
	fields := make(commandprogram.Fields, len(argv))
	for i, word := range argv {
		fields[i].Value = word
	}
	spec, ok, err := commandprogram.ResolveCommand(fields)
	if err != nil || !ok || spec.ProgramSelector {
		return nil
	}
	return []string{spec.Name}
}

func installedProgram(family []toolcontract.CommandSpecification) *toolcontract.InstalledProgram {
	for _, command := range family {
		if command.InstalledProgram != nil {
			return command.InstalledProgram
		}
	}
	return nil
}

// programSubcommand returns argv from the subcommand on, empty when the
// program answers without one.
func programSubcommand(program *toolcontract.InstalledProgram, argv []string) (rest []string, decided bool) {
	for i := 0; i < len(argv); i++ {
		word := argv[i]
		name, _, attached := strings.Cut(word, "=")
		switch {
		case attached && slices.Contains(program.ValueOptions, name), slices.Contains(program.Options, word):
		case slices.Contains(program.AnsweringOptions, name):
			return nil, true
		case slices.Contains(program.ValueOptions, word):
			i++
		case slices.Contains(program.Subcommands, word):
			rest = slices.Clone(argv[i:])
			if same, ok := program.Synonyms[word]; ok {
				rest[0] = same
			}
			return rest, true
		default:
			return nil, false
		}
	}
	return nil, true
}
