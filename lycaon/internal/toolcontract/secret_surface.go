package toolcontract

import (
	"regexp"

	"github.com/lycaon/lycaon/pkg/api"
)

// SecretReferenceTokenPattern is the managed-secret reference token grammar,
// the host's value-free handle written wherever a secret's value would appear.
// Secret screening, command evaluation and the Python guest all read it here.
var SecretReferenceTokenPattern = regexp.MustCompile(`\{\{paintedwolf-secret:([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\}\}`)

// SecretSurface names the outbound screen that reviews a tool's resolved
// managed-secret references. Values equal secretmatch screen surfaces.
type SecretSurface string

const (
	SecretSurfaceNone        SecretSurface = ""
	SecretSurfaceCommand     SecretSurface = "command"
	SecretSurfaceTerminal    SecretSurface = "terminal"
	SecretSurfaceHTTPRequest SecretSurface = "http_request"
	SecretSurfaceMCP         SecretSurface = "mcp"
	SecretSurfaceFile        SecretSurface = "file"
)

// ProcessArguments reports whether resolved values reach a host process
// through tool arguments, screened by the executor before dispatch.
func (s SecretSurface) ProcessArguments() bool {
	return s == SecretSurfaceCommand || s == SecretSurfaceTerminal
}

// IsFile reports whether resolved values reach a file written to disk.
func (s SecretSurface) IsFile() bool {
	return s == SecretSurfaceFile
}

// AcceptsSecretReferences reports whether arguments resolve managed-secret references.
func (c Contract) AcceptsSecretReferences() bool {
	return c.SecretReferenceSurface != SecretSurfaceNone
}

// AcceptsSecretUse reports whether a call may declare secret_use: the
// reviewed services a launched process may pass its resolved values to.
func (c Contract) AcceptsSecretUse() bool {
	return c.SecretReferenceSurface.ProcessArguments()
}

// PythonSource describes the source workspace used by the running command.
type PythonSource struct {
	Worker, OnBranch, ReadOnly bool
}

// PythonSession carries the session and workspace facts seen by a Python entry.
type PythonSession struct {
	HasProject, AskMode bool
	Source              PythonSource
}

// NewPythonSession captures the project, round mode and source used by the entry.
func NewPythonSession(projectID string, askMode bool, source PythonSource) PythonSession {
	return PythonSession{HasProject: projectID != "", AskMode: askMode, Source: source}
}

// SessionPythonSource projects a prompt session and its observed worker job.
func SessionPythonSource(sess *api.Session, source PythonSource) PythonSession {
	if sess == nil {
		return PythonSession{}
	}
	source.Worker = sess.IsWorkerChild()
	return NewPythonSession(sess.ProjectID, sess.Mode == api.SessionModeAsk, source)
}

// PythonServices reports the host services available to the current entry.
type PythonServices struct {
	Runtime, Resolver bool
}

// PythonAuthority is the effective admission shared by the runner and its descriptions.
type PythonAuthority struct {
	ReadOnly, ResolvesSecrets bool
}

// RequestAuthority builds the request policy from the offered entry, session,
// invocation workspace and effective command profile.
func (s PythonSession) RequestAuthority(offered bool, services PythonServices, effects CommandEffects) PythonAuthority {
	readOnly := s.AskMode || s.Source.ReadOnly || s.Source.Worker && !s.Source.OnBranch || !effects.Allows(commandEffectBit(CommandMutation))
	return PythonAuthority{
		ReadOnly:        readOnly,
		ResolvesSecrets: offered && services.Runtime && services.Resolver && s.HasProject && !readOnly && effects.Allows(commandEffectBit(CommandNetworkEgress)),
	}
}
