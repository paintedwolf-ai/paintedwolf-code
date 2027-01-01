package promptloop

import (
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// A worker's last request offers the command that can deliver its result. The
// command may read and deliver, and changes no file.
func workerProseOfferedTools(sess *api.Session) []string {
	if sess != nil && sess.IsWorkerChild() {
		return []string{toolcontract.ToolCommand}
	}
	return []string{}
}

func workerProseAllowsTool(sess *api.Session, name string) bool {
	return sess != nil && sess.IsWorkerChild() && name == toolcontract.ToolCommand
}

func workerProseToolMetas(all []tools.ToolMeta, sess *api.Session) []tools.ToolMeta {
	if sess == nil || !sess.IsWorkerChild() {
		return all
	}
	for _, meta := range all {
		if meta.Name == toolcontract.ToolCommand {
			return []tools.ToolMeta{meta}
		}
	}
	return []tools.ToolMeta{{Name: toolcontract.ToolCommand}}
}
