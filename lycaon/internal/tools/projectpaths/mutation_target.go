package projectpaths

import (
	"errors"
	"io/fs"
	"path/filepath"
	"strings"
)

// MutationTarget resolves an exact parent immediately before the existing
// write door runs. It checks the shared mutation floor without recording or
// publishing effects. Callers must publish and record through that door.
func (p BoundPath) MutationTarget() (Resolved, error) {
	if p.Null {
		return Resolved{}, invalidOperand(p.Resolved.DisplayPath, OperandNullDevice)
	}
	if p.admitMutation == nil {
		return Resolved{}, errors.New("path is not bound for a change")
	}
	split := strings.LastIndexByte(p.exactRelative, byte(filepath.Separator))
	parent, name := ".", p.exactRelative
	if split >= 0 {
		parent, name = p.exactRelative[:split], p.exactRelative[split+1:]
	}
	if name == "" || name == "." || name == ".." {
		return Resolved{}, &fs.PathError{Op: "change", Path: p.Resolved.DisplayPath, Err: fs.ErrInvalid}
	}
	root, err := p.openRoot()
	if err != nil {
		return Resolved{}, PathOperationError(p.Resolved.DisplayPath, err)
	}
	defer func() { _ = root.Close() }()
	actual, err := root.Canonical(parent)
	if err != nil {
		return Resolved{}, PathOperationError(p.Resolved.DisplayPath, err)
	}
	resolved, err := p.admitMutation(filepath.Join(actual, name))
	if err == nil {
		err = p.checkDatabaseLink(root)
	}
	return resolved, err
}
