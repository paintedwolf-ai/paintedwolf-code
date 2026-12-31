package commandprogram

import (
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/packageexec"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// maxProgramStarters bounds the programs read that only start another one.
const maxProgramStarters = 8

// InstalledCommands names the catalog commands an installed program's argv may
// run as, and those of the programs it starts, as env and a shell do; none for
// a program the catalog does not have. A subcommand the words do not decide,
// such as a person's own alias, may be any of the program's.
func InstalledCommands(argv []string) []string {
	return installedCommands(argv, maxProgramStarters)
}

func installedCommands(argv []string, starters int) []string {
	names := programCommands(argv)
	if len(argv) == 0 || starters == 0 {
		return names
	}
	for _, started := range packageexec.StartedPrograms(exec.Stage{Name: argv[0], Args: argv[1:]}) {
		names = append(names, installedCommands(append([]string{started.Name}, started.Args...), starters-1)...)
	}
	return names
}

func programCommands(argv []string) []string {
	commands, err := catalogCommands()
	if err != nil || len(argv) == 0 {
		return nil
	}
	argv = slices.Clone(argv)
	argv[0] = filepath.Base(argv[0])
	if name, subcommand, ok := strings.Cut(argv[0], "-"); ok && len(commands[argv[0]]) == 0 {
		// The program's own directory holds its subcommands as "git-commit".
		if program := installedProgram(commands[name]); program != nil && slices.Contains(program.Subcommands, subcommand) {
			argv = append([]string{name, subcommand}, argv[1:]...)
		}
	}
	family := commands[argv[0]]
	if program := installedProgram(family); program != nil {
		rest, decided := programSubcommand(program, argv[1:])
		if !decided {
			names := make([]string, len(family))
			for i, entry := range family {
				names[i] = entry.spec.Name
			}
			return names
		}
		argv = append(argv[:1:1], rest...)
	}
	fields := make(Fields, len(argv))
	for i, word := range argv {
		fields[i].Value = word
	}
	spec, ok, err := ResolveCommand(fields)
	if err != nil || !ok || spec.ProgramSelector {
		return nil
	}
	return []string{spec.Name}
}

func installedProgram(family []catalogCommandEntry) *toolcontract.InstalledProgram {
	for _, entry := range family {
		if entry.spec.InstalledProgram != nil {
			return entry.spec.InstalledProgram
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
