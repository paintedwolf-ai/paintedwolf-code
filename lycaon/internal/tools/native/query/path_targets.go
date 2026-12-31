package query

import (
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func queryPathTargets(argv commandprogram.BoundArgv, operands queryOperands) []commandprogram.PathTarget {
	targets := []commandprogram.PathTarget{}
	add := func(path commandprogram.Field, write bool) {
		projectpaths.AddFileTarget(&targets, path, write)
	}
	flag := func(key string) bool { _, ok := argv.Last(key); return ok }
	for _, item := range argv.Items {
		if item.Option == nil {
			continue
		}
		switch item.Option.ValueRole {
		case "path":
			for _, value := range item.Option.Values {
				add(value, argv.Command == "jq-edit" && item.Option.Key == "--path")
			}
		case "name-path-pair":
			if len(item.Option.Values) == 2 {
				add(item.Option.Values[1], false)
			}
		}
	}
	for i, path := range operands.files {
		// yq writes its first file, and python yq each of them.
		add(path, argv.Command == "yq" && flag("-i") && (i == 0 || pythonYqForm(argv)))
	}
	return targets
}

func pythonYqForm(argv commandprogram.BoundArgv) bool {
	if argv.Command != "yq" {
		return false
	}
	for _, key := range pythonYqFlags {
		if _, ok := argv.Last(key); ok {
			return true
		}
	}
	return false
}
