package resultlanding

import (
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/pkg/api"
)

func (p PromoteRoots) WritePrimaryBytes(task *api.WorkerTask, qualifiedPath string, content []byte) error {
	qualifiedPath = filepath.ToSlash(strings.TrimSpace(qualifiedPath))
	if qualifiedPath == "" || qualifiedPath == "." || sandbox.HasParentTraversal(qualifiedPath) {
		return nil
	}
	id, err := p.locateIdentity(task, qualifiedPath)
	if err != nil {
		return err
	}
	return p.writePrimaryBytesAt(task, id.RootID, id.ScopeRel, content, nil, nil)
}
