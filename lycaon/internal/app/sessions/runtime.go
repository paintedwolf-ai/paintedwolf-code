package sessions

import (
	"context"

	"github.com/lycaon/lycaon/internal/endpointprobe"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
)

// ResourceTracker tracks closers registered during runtime wiring.
type ResourceTracker interface {
	Track(name string, priority int, closeFn func(context.Context) error)
}

// Runtime holds the wired session manager, checkpoints, runtimes, and prompt engines.
type Runtime struct {
	Manager          *session.Host
	Store            *sessionstore.Repositories
	PromptEngine     *prompts.FileTemplateEngine
	Scratch          *scratch.Folders
	Invocations      invocation.Recorder
	Records          *recordcommits.Store
	Checkpoints      hitl.CheckpointManager
	ReviewSkips      *hitl.ContentReviewSkips
	ApprovalGate     hitl.ApprovalGate
	Decisions        sessiondecisions.Store
	GateRepeat       *approvalstate.GateRepeatLedger
	SandboxWriteRoot *approvalstate.SandboxPathGrantRuntime
	SandboxReadPath  *approvalstate.SandboxPathGrantRuntime
	SandboxListen    *approvalstate.SandboxPortGrantRuntime
	SandboxLoopback  *approvalstate.SandboxPortGrantRuntime
	// Endpoints observes the endpoints that waiting queries name.
	Endpoints *endpointprobe.Prober

	loopbackProvenance session.LoopbackProvenanceResolver
}
