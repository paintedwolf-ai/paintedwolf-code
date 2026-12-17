package textutil

import (
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// fileUtilities read or write the files their operands name, so they run in
// the program's working directory with those paths declared for admission.
var fileUtilities = map[string]bool{
	"sort": true, "uniq": true, "paste": true, "join": true,
	"comm": true, "tac": true, "sed": true, "awk": true,
	"cut": true, "column": true, "fold": true, "rev": true, "iconv": true,
}

func PathUtility(name string) bool { return fileUtilities[name] }

// pathTargets projects file operands and parsed script effects from the same
// bound grammar the utility executes.
func (o *Owners) pathTargets(argv commandprogram.BoundArgv, plan *preparedSed) []commandprogram.PathTarget {
	targets := []commandprogram.PathTarget{}
	add := func(path commandprogram.Field, write bool) {
		projectpaths.AddFileTarget(&targets, path, write)
	}
	for _, item := range argv.Items {
		if item.Option == nil || item.Option.ValueRole != "path" {
			continue
		}
		for _, value := range item.Option.Values {
			add(value, (argv.Command == "sort" || argv.Command == "iconv") && item.Option.Key == "-o")
		}
	}
	operands := argv.Operands()
	switch argv.Command {
	case "sort", "paste", "join", "comm", "tac", "cut", "column", "fold", "rev", "iconv":
		for _, operand := range operands {
			add(operand, false)
		}
	case "uniq":
		if len(operands) > 0 {
			add(operands[0], false)
		}
		if len(operands) > 1 {
			add(operands[1], true)
		}
	case "awk":
		if _, ok := argv.Last("-f"); !ok && len(operands) > 0 {
			operands = operands[1:]
		}
		for _, operand := range operands {
			add(operand, false)
		}
	case "sed":
		if plan == nil {
			break
		}
		if plan.program != nil {
			for _, path := range plan.program.ReadFiles() {
				add(commandprogram.Field{Value: path}, false)
			}
			for _, path := range plan.program.WriteFiles() {
				add(commandprogram.Field{Value: path}, true)
			}
		}
		for _, file := range plan.source.Files {
			add(file, plan.source.InPlace)
			if plan.source.InPlace && plan.source.Suffix != "" {
				file.Value = backupName(file.Value, plan.source.Suffix)
				add(file, true)
			}
		}
	}
	return targets
}
