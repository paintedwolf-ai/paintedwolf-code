package runstate

import "github.com/lycaon/lycaon/pkg/api"

type CommandMutation struct {
	OperationID string
	Kind        string
	InputDigest string
	ProjectDir  string
	Vars        map[string]any
	Messages    []api.Message
	Posture     api.SessionPosture
	Workers     WorkerMutation
	Teardown    *TeardownIntent
	Rejection   *PhaseGateUnmetError
	// ClearsStartState removes the chat's proposal and waiting plan.
	ClearsStartState bool
}

// TreeExit ends every active run of a chat.
type TreeExit struct {
	Reason    string
	Posture   api.SessionPosture
	Teardowns map[string]*TeardownIntent
	// ClearsStartState removes the chat's proposal and waiting plan.
	ClearsStartState bool
}

type WorkerMutation struct {
	HoldPending    bool
	CancelRunning  bool
	CancelAll      bool
	SupersedePhase string
}

type CommandRejection struct {
	Kind       string   `json:"kind"`
	Phase      string   `json:"phase"`
	Reason     string   `json:"reason"`
	FailedGate string   `json:"failed_gate"`
	Leaves     []string `json:"failed_leaves"`
}

type StartMutation struct {
	ManifestYAML           string
	BindSessionMode        bool
	ModeIntent             *api.SessionMode
	RequiresAgent          bool
	ProjectDir             string
	Vars                   map[string]any
	Messages               []api.Message
	Posture                api.SessionPosture
	AllowReplacementRebase bool
	ReplacementTeardowns   map[string]*TeardownIntent
	// ClearsProposal and ClearsWaitingPlan remove them from the chat's start record.
	ClearsProposal    bool
	ClearsWaitingPlan bool
}

type ChildStartMutation struct {
	ManifestYAML string
	ProjectDir   string
	Vars         map[string]any
	ParentVars   map[string]any
	Messages     []api.Message
	Posture      api.SessionPosture
	// ClearsWaitingPlan removes the plan that the child takes from the chat's start record.
	ClearsWaitingPlan bool
}
