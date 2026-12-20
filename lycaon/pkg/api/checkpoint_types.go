package api

// ContentApplyDecision is the human resolution for content_apply checkpoints.
type ContentApplyDecision string

const (
	ContentApplyApprove        ContentApplyDecision = "approve"
	ContentApplyReject         ContentApplyDecision = "reject"
	ContentApplyApprovePartial ContentApplyDecision = "approve_partial"
)

// SocketCapabilityAuthority is the effective authority for an AF_UNIX grant.
type SocketCapabilityAuthority string

const (
	SocketCapabilityAuthorityOutsideSandboxDaemon SocketCapabilityAuthority = "outside_sandbox_daemon"
)

type ApprovalPlanStage string

const (
	ApprovalPlanStagePreSpawn ApprovalPlanStage = "pre_spawn"
	ApprovalPlanStagePreDial  ApprovalPlanStage = "pre_dial"
	ApprovalPlanStagePreSend  ApprovalPlanStage = "pre_send"
)

type ApprovalSubjectKind string

const (
	ApprovalSubjectKindAction          ApprovalSubjectKind = "action"
	ApprovalSubjectKindActionSet       ApprovalSubjectKind = "action_set"
	ApprovalSubjectKindSocketSet       ApprovalSubjectKind = "socket_set"
	ApprovalSubjectKindDirectIP        ApprovalSubjectKind = "direct_ip"
	ApprovalSubjectKindProcessControl  ApprovalSubjectKind = "process_control"
	ApprovalSubjectKindHostExecution   ApprovalSubjectKind = "host_execution"
	ApprovalSubjectKindLocalPort       ApprovalSubjectKind = "local_port"
	ApprovalSubjectKindDestinationSet  ApprovalSubjectKind = "destination_set"
	ApprovalSubjectKindPathAccess      ApprovalSubjectKind = "path_access"
	ApprovalSubjectKindSecret          ApprovalSubjectKind = "secret"
	ApprovalSubjectKindPackageSet      ApprovalSubjectKind = "package_set"
	ApprovalSubjectKindCredentialStore ApprovalSubjectKind = "credential_store"
)

// AllApprovalSubjectKinds returns every declared ApprovalSubjectKind.
func AllApprovalSubjectKinds() []ApprovalSubjectKind {
	return []ApprovalSubjectKind{
		ApprovalSubjectKindAction, ApprovalSubjectKindActionSet, ApprovalSubjectKindSocketSet, ApprovalSubjectKindDirectIP,
		ApprovalSubjectKindProcessControl, ApprovalSubjectKindHostExecution, ApprovalSubjectKindLocalPort,
		ApprovalSubjectKindDestinationSet, ApprovalSubjectKindPathAccess, ApprovalSubjectKindSecret,
		ApprovalSubjectKindPackageSet, ApprovalSubjectKindCredentialStore,
	}
}

type ApprovalPathAccess string

const (
	ApprovalPathAccessRead  ApprovalPathAccess = "read"
	ApprovalPathAccessWrite ApprovalPathAccess = "write"
)

// ApprovalTargetKind is what one reviewed target of an approval subject is.
type ApprovalTargetKind string

const (
	ApprovalTargetKindAction            ApprovalTargetKind = "action"
	ApprovalTargetKindActionSet         ApprovalTargetKind = "action_set"
	ApprovalTargetKindTool              ApprovalTargetKind = "tool"
	ApprovalTargetKindHostResource      ApprovalTargetKind = "host_resource"
	ApprovalTargetKindPackage           ApprovalTargetKind = "package"
	ApprovalTargetKindSocket            ApprovalTargetKind = "socket"
	ApprovalTargetKindDestination       ApprovalTargetKind = "destination"
	ApprovalTargetKindDirectIP          ApprovalTargetKind = "direct_ip"
	ApprovalTargetKindSecret            ApprovalTargetKind = "secret"
	ApprovalTargetKindSecretRecipient   ApprovalTargetKind = "secret_recipient"
	ApprovalTargetKindProcessInventory  ApprovalTargetKind = "process_inventory"
	ApprovalTargetKindProcess           ApprovalTargetKind = "process"
	ApprovalTargetKindProcessControl    ApprovalTargetKind = "process_control"
	ApprovalTargetKindCredentialStore   ApprovalTargetKind = "credential_store"
	ApprovalTargetKindHostExecution     ApprovalTargetKind = "host_execution"
	ApprovalTargetKindLocalPort         ApprovalTargetKind = "local_port"
	ApprovalTargetKindLocalListen       ApprovalTargetKind = "local_listen"
	ApprovalTargetKindLoopbackConnect   ApprovalTargetKind = "loopback_connect"
	ApprovalTargetKindPath              ApprovalTargetKind = "path"
	ApprovalTargetKindReadPath          ApprovalTargetKind = "read_path"
	ApprovalTargetKindWriteRoot         ApprovalTargetKind = "write_root"
	ApprovalTargetKindCredentialFile    ApprovalTargetKind = "credential_file"
	ApprovalTargetKindKeyMaterial       ApprovalTargetKind = "key_material"
	ApprovalTargetKindControlPlaneRead  ApprovalTargetKind = "control_plane_read"
	ApprovalTargetKindControlPlaneWrite ApprovalTargetKind = "control_plane_write"
)

type ApprovalSecretOriginKind string

const (
	ApprovalSecretOriginFile  ApprovalSecretOriginKind = "file"
	ApprovalSecretOriginField ApprovalSecretOriginKind = "field"
)

// ApprovalSecretDestinationKind names who receives a screened send.
type ApprovalSecretDestinationKind string

const (
	// ApprovalSecretDestinationModelProvider is the configured AI provider; the
	// model reads the send.
	ApprovalSecretDestinationModelProvider ApprovalSecretDestinationKind = "model_provider"
	// ApprovalSecretDestinationService is an external destination addressed by URL.
	ApprovalSecretDestinationService ApprovalSecretDestinationKind = "service"
	// ApprovalSecretDestinationProcess is a local process whose onward
	// destinations are not observed here.
	ApprovalSecretDestinationProcess ApprovalSecretDestinationKind = "process"
	// ApprovalSecretDestinationFile is a local file on disk.
	ApprovalSecretDestinationFile ApprovalSecretDestinationKind = "file"
)

// ApprovalSecretSurface names which host-mediated outbound seam raised a secret approval.
type ApprovalSecretSurface string

const (
	ApprovalSecretSurfaceWebSearch        ApprovalSecretSurface = "web_search"
	ApprovalSecretSurfaceFetchURL         ApprovalSecretSurface = "fetch_url"
	ApprovalSecretSurfaceHTTPRequest      ApprovalSecretSurface = "http_request"
	ApprovalSecretSurfaceMCP              ApprovalSecretSurface = "mcp"
	ApprovalSecretSurfaceModelRequest     ApprovalSecretSurface = "model_request"
	ApprovalSecretSurfaceVisualPerception ApprovalSecretSurface = "visual_perception"
	ApprovalSecretSurfaceCommand          ApprovalSecretSurface = "command"
	ApprovalSecretSurfaceTerminal         ApprovalSecretSurface = "terminal"
	ApprovalSecretSurfaceFile             ApprovalSecretSurface = "file"
)

// ApprovalSecretLocation is the host-authored secret identity line.
type ApprovalSecretLocation struct {
	SecretNames      []string                      `json:"secret_names,omitempty"`
	Recipients       []ApprovalSecretRecipient     `json:"recipients,omitempty"`
	Origin           string                        `json:"origin"`
	Destination      string                        `json:"destination"`
	OriginKind       ApprovalSecretOriginKind      `json:"origin_kind"`
	DestinationKind  ApprovalSecretDestinationKind `json:"destination_kind"`
	Path             string                        `json:"path,omitempty"`
	Line             int                           `json:"line,omitempty"`
	RevealToolCallID string                        `json:"reveal_tool_call_id,omitempty"`
}

type ApprovalOptionKind string

const (
	ApprovalOptionKindCurrentAction ApprovalOptionKind = "current_action"
	ApprovalOptionKindLease         ApprovalOptionKind = "lease"
	ApprovalOptionKindRedacted      ApprovalOptionKind = "redacted"
	ApprovalOptionKindQuiet         ApprovalOptionKind = "quiet"
	ApprovalOptionKindTracked       ApprovalOptionKind = "tracked"
)

type ApprovalOptionRung string

const (
	ApprovalOptionRungRedacted  ApprovalOptionRung = "redacted"
	ApprovalOptionRungTracked   ApprovalOptionRung = "tracked"
	ApprovalOptionRungUnchanged ApprovalOptionRung = "unchanged"
	ApprovalOptionRungOnce      ApprovalOptionRung = "once"
	ApprovalOptionRungDay       ApprovalOptionRung = "day"
	ApprovalOptionRungChat      ApprovalOptionRung = "chat"
	ApprovalOptionRungProject   ApprovalOptionRung = "project"
	ApprovalOptionRungDevice    ApprovalOptionRung = "device"
)

type ApprovalOptionDecision string

const (
	ApprovalOptionDecisionApprove ApprovalOptionDecision = "approve"
	ApprovalOptionDecisionRedact  ApprovalOptionDecision = "redact"
	ApprovalOptionDecisionTrack   ApprovalOptionDecision = "track"
)

// ResolveCheckpointRequest is discriminated by kind.
type ResolveCheckpointRequest struct {
	Kind CheckpointKind `json:"kind"`

	// tool_approval
	Action ApprovalDecisionAction `json:"action,omitempty"`
	// OptionID selects one exact host-authored option from tool_approval.plan.
	OptionID string `json:"option_id,omitempty"`
	// PathRungs selects one rung per entry in tool_approval.plan.path_subjects
	// (0 for the requested path itself, 1 for its parent folder, up to "/").
	PathRungs []int `json:"path_rungs,omitempty"`
	// Presence is the desktop shell's proof for an option that releases
	// values a person holds.
	Presence *PresenceProof `json:"presence,omitempty"`
	// Guidance adds non-authorizing direction to a denying resolution.
	Guidance string                      `json:"guidance,omitempty"`
	Secrets  []PromptSecretReferencePart `json:"secrets,omitempty"`

	// Decision uses the vocabulary defined by the checkpoint kind.
	Decision string `json:"decision,omitempty"`
	// ApprovedHunks selects host-authored hunk IDs.
	ApprovedHunks []string `json:"approved_hunks,omitempty"`
}

// ApprovalDecisionAction is the tool-approval resolution action.
type ApprovalDecisionAction string

const (
	ApprovalActionApprove ApprovalDecisionAction = "approve"
	ApprovalActionReject  ApprovalDecisionAction = "reject"
)

// PresentedFact is one cited input behind an approval card.
type PresentedFact struct {
	Gate   ApprovalGate `json:"gate,omitempty"`
	Key    string       `json:"key"`
	Value  string       `json:"value"`
	Source string       `json:"source"`
}
