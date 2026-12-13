package projectpaths

import (
	"strings"
	"syscall"
)

// UtilityMessage is the text a command-line utility prints for errno: the
// operating system's description of it with the first letter capitalised, as
// coreutils prints strerror. Native tools take every such message from here.
func UtilityMessage(errno syscall.Errno) string {
	text := errno.Error()
	return strings.ToUpper(text[:1]) + text[1:]
}
