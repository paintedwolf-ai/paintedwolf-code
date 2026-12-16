package toolreach

import (
	"strings"

	"github.com/lycaon/lycaon/internal/hostsyntax"
	"github.com/lycaon/lycaon/internal/projectroot"
)

// PythonPath renders a session address such as "@output/rel" as a Python
// expression for the same file, read through the folder variable the python
// tool exports. It refuses other words and absolute remainders, which
// os.path.join would resolve outside the folder.
func PythonPath(address string) (hostsyntax.Python, bool) {
	area, rel, ok := projectroot.SessionAddress(address)
	if !ok || strings.HasPrefix(rel, "/") {
		return hostsyntax.Python{}, false
	}
	return hostsyntax.PythonFolderPath(area, rel), true
}
