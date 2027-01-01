package pythondocuments

import (
	"context"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// ReadRules answers for one program which files on the host a person's rules
// keep from it. Paths are absolute host paths.
type ReadRules interface {
	// Hides reports, and records, an entry that a listing leaves out.
	Hides(path string) bool
	// Holds reports a file whose content takes an answer that nobody has given.
	Holds(path string) bool
	// ReviewRead answers before the program gets the content of the file at
	// reached, which it opened as named. It can wait for a person.
	ReviewRead(ctx context.Context, named, reached string) error
}

// hostContent passes files of the host to a program as its rules allow.
type hostContent struct{ rules ReadRules }

func (c hostContent) hides(path string) bool { return c.rules != nil && c.rules.Hides(path) }

// open reports that the program reads the file at reached, unless a rule keeps
// it back.
func (c hostContent) open(ctx context.Context, named, reached string) pythonruntime.Errno {
	if c.rules != nil && reached != "" {
		if err := c.rules.ReviewRead(ctx, named, reached); err != nil {
			return mapOSErrno(err)
		}
	}
	evidence.ReportContentRead(ctx, reached)
	return pythonruntime.ErrnoSuccess
}
