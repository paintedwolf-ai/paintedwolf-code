package launchbroker

// The call-channel reports are portable so the desktop shell's reader can be
// checked against them on every platform.

// PeerMatch reports the broker's fail-closed attribution decision.
type PeerMatch struct {
	Matched bool   `json:"matched"`
	PID     int    `json:"pid,omitempty"`
	Handle  uint64 `json:"handle,omitempty"`
}

// GitHelperMatch reports the broker's fail-closed Git helper verification result.
type GitHelperMatch struct {
	Verified bool `json:"verified"`
}

// ErrorCodeNotFound reports that the requested program does not exist on the
// host or on the request's PATH.
const ErrorCodeNotFound = "not_found"

// Event is one report on a call channel.
type Event struct {
	Started   int             `json:"started,omitempty"`
	Exited    bool            `json:"exited,omitempty"`
	Code      int             `json:"code,omitempty"`
	Signal    int             `json:"signal,omitempty"`
	Error     string          `json:"error,omitempty"`
	ErrorCode string          `json:"error_code,omitempty"`
	Peer      *PeerMatch      `json:"peer,omitempty"`
	GitHelper *GitHelperMatch `json:"git_helper,omitempty"`

	Executable *bool `json:"executable,omitempty"`
}
