package forbiddencalls

import (
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const nativeDir = "internal/tools/native"
const commandDir = nativeDir + "/command"

var commandImports = []invariants.Invariant{{
	Name:    "command-imports-only-declared-native-seams",
	Claim:   "Command adapters import only declared native interfaces to keep the evaluator independent of host internals.",
	Anchors: []invariants.Anchor{invariants.Package(commandDir)},
	Check: func(r *invariants.Run) {
		native := r.Go().Pkg(nativeDir)
		own := r.Go().Pkg(commandDir)
		allowed := []string{native + "/toolkit", native + "/terminal", own}
		// The parts that the command package is split into keep to its seams.
		dirs := []string{commandDir}
		for i := 0; i < len(dirs); i++ {
			for _, f := range r.GoFiles(func(f *invariants.GoFile) bool { return f.Dir == dirs[i] }, commandDir) {
				for _, spec := range f.Syntax().Imports {
					importPath, err := strconv.Unquote(spec.Path.Value)
					r.Must(err)
					if part, ok := strings.CutPrefix(importPath, own+"/"); ok {
						if dir := commandDir + "/" + part; !slices.Contains(dirs, dir) {
							dirs = append(dirs, dir)
						}
						continue
					}
					if (importPath == native || strings.HasPrefix(importPath, native+"/")) && !slices.Contains(allowed, importPath) {
						r.ReportAt(spec.Pos(), f.Site(spec.Pos()), "command imports %s outside its native seams", importPath)
					}
				}
			}
		}
	},
}}
