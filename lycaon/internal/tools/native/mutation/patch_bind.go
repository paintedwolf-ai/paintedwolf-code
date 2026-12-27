package mutation

import (
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/lycaon/lycaon/internal/toolrejection"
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

// patchInput reads the patch from -i FILE, the PATCHFILE operand, or stdin.
// A file input is pinned like any other captured source.
func (inv *invocation) patchInput(dir string, operands []string) ([]byte, error) {
	name, ok := inv.value("-i")
	if !ok && len(operands) == 2 {
		name, ok = operands[1], true
	}
	if !ok || name == "-" {
		return inv.stdinBounded("stream_bytes")
	}
	bound, err := inv.bind(inDir(inv.paths, dir, name), false)
	if err != nil {
		return nil, err
	}
	return inv.owners.CapturePatchInput(inv.ctx, inv.tc, inv.request.Invocation.Identity.ExecutionID, bound.Resolved.Abs)
}

// bindPatchSection resolves a section's names: ORIGFILE when given, the
// names with -p N components removed, or with no -p a Git section's names
// past a/ and b/ and a traditional name as written when its directory
// exists, otherwise its base name (GNU's default).
func (inv *invocation) bindPatchSection(file patchapply.File, dir string, operands []string, strip int, stripSet bool) (*patchSection, error) {
	if !stripSet && file.Git {
		strip = 1
	}
	oldName, newName, err := file.Names(strip)
	if err != nil {
		return nil, inv.usage(file.NewName, "a name with enough components for -p")
	}
	for _, name := range []*string{&oldName, &newName} {
		if *name == "" {
			continue
		}
		if len(operands) > 0 {
			*name = operands[0]
		} else if !stripSet && !file.Git {
			selected, err := inv.defaultPatchName(dir, *name)
			if err != nil {
				return nil, patchSelectionError(*name, err)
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
		operand := inDir(inv.paths, dir, *name)
		bound, err := inv.bindStructured(operand)
		if err != nil {
			return nil, patchSelectionError(operand, err)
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

// Binding failed before draft saves or publication. Report ordinary file
// errors using the command operand, without exposing the resolved host path.
func patchSelectionError(operand string, err error) error {
	var pathErr *projectpaths.PathError
	if toolrejection.AsToolReject(err) != nil || errors.As(err, &pathErr) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var errno syscall.Errno
	if errors.Is(err, os.ErrNotExist) {
		errno = syscall.ENOENT
	} else if !errors.As(err, &errno) {
		return err
	}
	switch errno {
	case syscall.ENOENT, syscall.ENOTDIR, syscall.ENAMETOOLONG, syscall.ELOOP, syscall.EACCES:
		return &projectpaths.UtilityError{Operand: operand, Message: projectpaths.UtilityMessage(errno)}
	default:
		return err
	}
}

func (inv *invocation) defaultPatchName(dir, name string) (string, error) {
	parent := path.Dir(name)
	if parent == "." || path.IsAbs(name) || filepath.IsAbs(name) || projectpaths.DatabaseAddress(inv.paths, name) {
		return name, nil
	}
	info, found, err := inv.paths.LookupOperand(inv.ctx, inDir(inv.paths, dir, parent))
	if err != nil {
		return "", err
	}
	if found && info.Mode.IsDir() {
		return name, nil
	}
	return path.Base(name), nil
}
