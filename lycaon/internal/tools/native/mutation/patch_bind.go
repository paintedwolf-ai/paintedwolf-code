package mutation

import (
	"path"
	"path/filepath"
	"strconv"

	"github.com/lycaon/lycaon/internal/tools/native/patchapply"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// count reads a non-negative integer option value.
func (inv *invocation) count(key string) (int, bool, error) {
	raw, ok := inv.value(key)
	if !ok {
		return 0, false, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, true, inv.usage(raw, "a non-negative number for "+key)
	}
	return n, true, nil
}

// Keep managed addresses intact before -d or -C joins and cleans a path.
func inDir(paths *projectpaths.ProgramPaths, dir, name string) string {
	if dir == "" || name == "" || filepath.IsAbs(name) || path.IsAbs(name) || projectpaths.DatabaseAddress(paths, name) {
		return name
	}
	return path.Join(dir, name)
}

// readInput reads the patch from -i FILE, the PATCHFILE operand, or stdin.
// A file input is pinned like any other captured source.
func (p *patchRun) readInput() ([]byte, error) {
	name, ok := p.value("-i")
	if !ok && len(p.operands) == 2 {
		name, ok = p.operands[1], true
	}
	if !ok || name == "-" {
		return p.stdinBounded("stream_bytes")
	}
	bound, err := p.bind(inDir(p.paths, p.dir, name), false)
	if err != nil {
		return nil, err
	}
	return p.owners.CapturePatchInput(p.ctx, p.tc, p.request.Invocation.Identity.ExecutionID, bound.Resolved.Abs)
}

// bindSection resolves a section's names: ORIGFILE when given, the
// names with -p N components removed, or with no -p a Git section's names
// past a/ and b/ and a traditional name as written when its directory
// exists, otherwise its base name (GNU's default).
func (p *patchRun) bindSection(file patchapply.File) (*patchSection, error) {
	strip := p.strip
	if !p.stripSet && file.Git {
		strip = 1
	}
	oldName, newName, err := file.Names(strip)
	if err != nil {
		return nil, p.usage(file.NewName, "a name with enough components for -p")
	}
	for _, name := range []*string{&oldName, &newName} {
		if *name == "" {
			continue
		}
		if len(p.operands) > 0 {
			*name = p.operands[0]
		} else if !p.stripSet && !file.Git {
			selected, err := p.defaultName(*name)
			if err != nil {
				return nil, selectionError(*name, err)
			}
			*name = selected
		}
	}
	section := &patchSection{file: file, display: newName}
	if section.display == "" {
		section.display = oldName
	}
	for _, name := range []*string{&oldName, &newName} {
		if *name == "" {
			continue
		}
		operand := inDir(p.paths, p.dir, *name)
		bound, err := p.bindStructured(operand)
		if err != nil {
			return nil, err
		}
		*name = bound.Resolved.Abs
	}
	if newName == "" {
		// A deletion that leaves content behind rewrites the file instead.
		newName = oldName
	}
	section.target = PatchTarget{OldAbs: oldName, NewAbs: newName}
	return section, nil
}

func (p *patchRun) defaultName(name string) (string, error) {
	parent := path.Dir(name)
	if parent == "." || path.IsAbs(name) || filepath.IsAbs(name) || projectpaths.DatabaseAddress(p.paths, name) {
		return name, nil
	}
	info, found, err := p.paths.LookupOperand(p.ctx, inDir(p.paths, p.dir, parent))
	if projectpaths.Reviewable(p.tc, err, p.paths.Absolute(inDir(p.paths, p.dir, parent)), true) {
		return name, nil
	}
	if err != nil {
		return "", err
	}
	if found && info.Mode.IsDir() {
		return name, nil
	}
	return path.Base(name), nil
}
