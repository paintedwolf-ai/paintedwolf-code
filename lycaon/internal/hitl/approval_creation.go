package hitl

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/osrefusal"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// ApprovedCreationsForSubject binds each missing Create entry of s (shallowest
// first) to the reviewed parent identity of the shallowest missing ancestor (D7).
func ApprovedCreationsForSubject(s pathgrant.Subject) ([]ApprovedWriteRootCreation, error) {
	if len(s.Create) == 0 {
		return nil, nil
	}
	shallowest := s.Create[0]
	unavailable := func(err error) ([]ApprovedWriteRootCreation, error) {
		ref, classified := osrefusal.Classify(err, filepath.Dir(shallowest))
		if !classified {
			ref.Path = filepath.Dir(shallowest)
		}
		return nil, errors.Join(err, &toolrejection.ToolReject{
			Code: policycode.ApprovalCreationUnavailable, Data: ref.Facts(), BeforeEffect: true,
		})
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(shallowest))
	if err != nil {
		return unavailable(err)
	}
	info, err := os.Lstat(parent)
	if err != nil {
		return unavailable(err)
	}
	if !info.IsDir() {
		return unavailable(syscall.ENOTDIR)
	}
	if ref, refused := osrefusal.CheckCreateInDir(parent); refused {
		return unavailable(&osrefusal.Error{Refusal: ref, Err: ref.Errno})
	}
	parentID, err := fspath.EntryIdentity(parent)
	if err != nil {
		return unavailable(err)
	}
	out := make([]ApprovedWriteRootCreation, 0, len(s.Create))
	for i, entry := range s.Create {
		c := ApprovedWriteRootCreation{
			Path: entry,
			File: s.CreationIsFile(entry),
		}
		if i == 0 {
			c.ParentIdentity = parentID
		}
		out = append(out, c)
	}
	return out, nil
}
