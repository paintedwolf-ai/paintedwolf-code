package wiring

import (
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/tools"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func AnyMessageContains(msgs []wire.Message, sub string) bool {
	for _, m := range msgs {
		if strings.Contains(m.Content, sub) || (m.WorkerSummary != nil && strings.Contains(m.WorkerSummary.Envelope, sub)) {
			return true
		}
	}
	return false
}

func WiringToolContext(sessionID, dir string) tools.ToolContext {
	roots := []projectroot.RootRef{{ID: "r1", Label: "root", Path: dir, IsPrimary: true}}
	return tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID},
		Source: tools.InvocationSource{Roots: roots,
			ActiveRootID: "r1"},
	}
}

// WiringWorkerToolContext is the call of a worker's round in its own chat.
func WiringWorkerToolContext(child *wire.Session, dir, jobID string) tools.ToolContext {
	tctx := WiringToolContext(child.ID, dir)
	tctx.Identity.WorkerJobID = jobID
	tctx.Identity.ParentSessionID = child.ParentSessionID
	return tctx
}

func SchemaHasTool(metas []tools.ToolMeta, name string) bool {
	for _, meta := range metas {
		if meta.Name == name {
			return true
		}
	}
	return false
}
