package projectpaths

import (
	"errors"
	"io/fs"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/osrefusal"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// UtilityMessage capitalizes the system's errno description as coreutils does.
func UtilityMessage(errno syscall.Errno) string {
	text := errno.Error()
	return strings.ToUpper(text[:1]) + text[1:]
}

// UtilityFailure translates ordinary operand failures. Policy and resource
// stops retain their structured errors and stop the operation.
func UtilityFailure(out *tools.ToolInvocationOut, operand string, err error) (string, bool) {
	if reject := toolrejection.AsToolReject(err); reject != nil {
		switch reject.Code {
		case policycode.ReadPathNotFound:
			return UtilityMessage(syscall.ENOENT), true
		case policycode.ReadIsDirectory:
			return UtilityMessage(syscall.EISDIR), true
		}
		return "", false
	}
	var pathErr *PathError
	var ruled *PathRuleError
	switch {
	case errors.As(err, &ruled):
		out.WithLock(func(o *tools.ToolInvocationOut) {
			o.Facts = o.Facts.WithLeftOut(guidance.LeftOutPath{Path: ruled.Path, Rule: ruled.Rule.Named, Asks: ruled.Rule.Asks})
		})
		return UtilityMessage(syscall.EACCES), true
	case errors.As(err, &pathErr):
		return "", false
	case errors.Is(err, fs.ErrNotExist):
		return UtilityMessage(syscall.ENOENT), true
	case errors.Is(err, syscall.EISDIR):
		return UtilityMessage(syscall.EISDIR), true
	}
	return permissionMessage(out, operand, err)
}

func permissionMessage(out *tools.ToolInvocationOut, operand string, err error) (string, bool) {
	ref, ok := osrefusal.Classify(err, operand)
	if !ok {
		return "", false
	}
	out.WithLock(func(o *tools.ToolInvocationOut) {
		o.Facts = o.Facts.WithSystemRefusal(&ref)
	})
	if ref.Errno != 0 {
		return UtilityMessage(ref.Errno), true
	}
	return UtilityMessage(syscall.EACCES), true
}
