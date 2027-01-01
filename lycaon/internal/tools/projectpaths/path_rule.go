package projectpaths

import (
	"errors"
	"fmt"
	"io/fs"
	"syscall"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/tools"
)

// PathRuleError is a file that a path rule keeps from being read. To a command
// it is a file it may not open, so a walk leaves it out and goes on.
type PathRuleError struct {
	Path string
	Rule pathrule.Rule
}

func (e *PathRuleError) Error() string {
	return fmt.Sprintf("open %s: %v (path rule %s)", e.Path, syscall.EACCES, e.Rule.Named)
}

func (e *PathRuleError) Unwrap() error {
	return &fs.PathError{Op: "open", Path: e.Path, Err: syscall.EACCES}
}

// AdmitRuledRead refuses a file that a path rule keeps closed. Every door to a
// file's text asks it, also the one that serves unsaved text without opening
// the file.
func AdmitRuledRead(tc tools.ToolContext, actual string) error {
	if rule, held := tc.Files.ClosedPlaces.At(actual, pathrule.Read); held {
		return &PathRuleError{Path: actual, Rule: rule}
	}
	return nil
}

// AdmitAskedRead is AdmitRuledRead for a door that asks the person about the
// file before it is read. Only a rule that denies, or one that nobody can be
// asked about, closes the file here.
func AdmitAskedRead(tc tools.ToolContext, actual string) error {
	err := AdmitRuledRead(tc, actual)
	var ruled *PathRuleError
	if tc.Files.FileReadReview != nil && errors.As(err, &ruled) && ruled.Rule.Asks {
		return nil
	}
	return err
}

// RecordLeftOut puts a file that a path rule kept closed on the call's result.
func RecordLeftOut(out *tools.ToolInvocationOut, ruled *PathRuleError) {
	out.WithLock(func(o *tools.ToolInvocationOut) {
		o.Facts = o.Facts.WithLeftOut(guidance.LeftOutPath{Path: ruled.Path, Rule: ruled.Rule.Named, Asks: ruled.Rule.Asks})
	})
}
