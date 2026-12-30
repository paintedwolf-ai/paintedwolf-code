package projectpaths

import (
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/osrefusal"
)

// UtilityMessage is the text a command-line utility prints for errno: the
// operating system's description of it with the first letter capitalised, as
// coreutils prints strerror. Native tools take every such message from here.
func UtilityMessage(errno syscall.Errno) string {
	text := errno.Error()
	return strings.ToUpper(text[:1]) + text[1:]
}

// PermissionUtilityMessage maps OS-level permission and read-only refusals to
// their distinct utility diagnostics without collapsing EPERM, EACCES, and EROFS.
func PermissionUtilityMessage(err error) (string, bool) {
	ref, ok := osrefusal.Classify(err, "")
	if !ok {
		return "", false
	}
	if ref.Errno != 0 {
		return UtilityMessage(ref.Errno), true
	}
	return UtilityMessage(syscall.EACCES), true
}
