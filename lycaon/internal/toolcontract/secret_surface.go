package toolcontract

import "github.com/lycaon/lycaon/pkg/api"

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
	// PublicImports is the sorted, deduplicated public import inventory from
	// the validated active manifest (nil when unavailable; non-nil empty slice
	// when available with 0 public imports).
	PublicImports []string `json:"public_imports,omitempty"`
	// ImageID identifies the active bundled Python image for offer invalidation.
	ImageID string `json:"image_id,omitempty"`
}

// CommandPythonOfferView is the resolved, request-captured Reader view
// consumed by the provider-facing command tool description renderer.
// PublicImports is nil when unavailable/absent and non-nil (possibly empty)
// when a validated active manifest is available for this request.
type CommandPythonOfferView struct {
	BundledAvailable bool
	ResolvesSecrets  bool
	PublicImports    []string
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
